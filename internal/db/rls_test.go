package db

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The Day 11 acceptance bar: "RLS test fails if the app forgets a filter."
// Since 0032 the policy fails closed:
//
//   * bound statement (app.tenant_id GUC names a tenant): strict equality —
//     a query that forgot its WHERE can only ever see the bound tenant's
//     rows, and WITH CHECK refuses another tenant's writes;
//   * unbound statement (GUC unset or empty): zero rows. Cross-tenant work
//     belongs to quikticket_worker, not to an empty GUC.
//
// These tests connect as the unprivileged quikticket_app role (the runtime
// user a real deployment should use). The superuser owner bypasses policies,
// so testing through the owner would prove nothing.

// rlsExcluded mirrors the tables left without a tenant_isolation policy.
// groups and group_members are protected as of 0032.
var rlsExcluded = map[string]string{
	"sessions":                "token-hash login bootstrap",
	"api_tokens":              "token-hash auth bootstrap",
	"auth_attempts":           "pre-auth lockout bookkeeping",
	"invites":                 "accept flow resolves tenant from the token",
	"memberships":             "login resolves user→tenant",
	"roles":                   "authz grant resolution",
	"outbox_events":           "cross-tenant worker drain queue",
	"webhook_deliveries":      "worker retry scanner",
	"notification_deliveries": "worker retry scanner",
	"mcp_tool_calls":          "call telemetry written off the pool",
	"idempotency_keys":        "middleware plumbing",
}

func tenantTables(t *testing.T, c *pgx.Conn) []string {
	t.Helper()
	rows, err := c.Query(context.Background(), `
		SELECT table_name FROM information_schema.columns
		WHERE table_schema='public' AND column_name='tenant_id' ORDER BY table_name`)
	if err != nil {
		t.Fatalf("list tenant tables: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func protectedTables(t *testing.T, c *pgx.Conn) []string {
	t.Helper()
	rows, err := c.Query(context.Background(), `
		SELECT DISTINCT tablename FROM pg_policies WHERE policyname='tenant_isolation' ORDER BY 1`)
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// TestRLSWrongTenantFailClosed: a session bound to a tenant that owns
// nothing — exactly what a tenant mix-up looks like — must see zero rows on
// every protected table. This is the backstop half of the 0014 contract.
func TestRLSWrongTenantFailClosed(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, adminDSN(t))
	if err != nil {
		t.Skipf("postgres unreachable: %v", err)
	}
	defer c.Close(ctx)

	tables := protectedTables(t, c)
	if _, err := c.Exec(ctx, `BEGIN; SET LOCAL ROLE quikticket_app`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if _, err := c.Exec(ctx, `SELECT set_config('app.tenant_id', '11111111-1111-7111-8111-111111111111', true)`); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range tables {
		var n int64
		if err := c.QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil {
			t.Fatalf("count %s bound to stranger tenant: %v", tbl, err)
		}
		if n != 0 {
			t.Errorf("bound-to-stranger session saw %d rows in %s; a tenant mix-up must leak nothing", n, tbl)
		}
	}
	if _, err := c.Exec(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}

// TestRLSUnboundFailClosed: an empty or unset app.tenant_id denies every
// row. The CASE predicate must not raise 22P02 on the empty string. The
// owner count is taken first so a table the seed left empty is still
// distinguished from a policy that errors.
func TestRLSUnboundFailClosed(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, adminDSN(t))
	if err != nil {
		t.Skipf("postgres unreachable: %v", err)
	}
	defer c.Close(ctx)

	tables := protectedTables(t, c)
	if len(tables) == 0 {
		t.Fatal("no tenant_isolation policies; migration 0032 not applied?")
	}

	for _, guc := range []string{"", "<unset>"} {
		tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		for _, tbl := range tables {
			var ownerN int64
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&ownerN); err != nil {
				tx.Rollback(ctx)
				t.Fatalf("owner count %s: %v", tbl, err)
			}
			_ = ownerN
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE quikticket_app`); err != nil {
			tx.Rollback(ctx)
			t.Fatalf("set role: %v", err)
		}
		if guc == "" {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', '', true)`); err != nil {
				tx.Rollback(ctx)
				t.Fatal(err)
			}
		}
		for _, tbl := range tables {
			var got int64
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&got); err != nil {
				tx.Rollback(ctx)
				t.Fatalf("unbound (guc=%q) count %s: %v", guc, tbl, err)
			}
			if got != 0 {
				t.Errorf("unbound (guc=%q) %s: saw %d rows; an unset tenant must see nothing", guc, tbl, got)
			}
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRLSPredicateDeniesUnsetTenant reads the stored policy. A regression
// to the 0014 "THEN true" arm would pass every row when the GUC is empty.
func TestRLSPredicateDeniesUnsetTenant(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, adminDSN(t))
	if err != nil {
		t.Skipf("postgres unreachable: %v", err)
	}
	defer c.Close(ctx)

	var open, closed int
	if err := c.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE pg_get_expr(p.polqual, c.oid) ILIKE '%THEN true%'),
			count(*) FILTER (WHERE pg_get_expr(p.polqual, c.oid) ILIKE '%THEN false%')
		FROM pg_policy p
		JOIN pg_class c ON c.oid = p.polrelid
		WHERE p.polname = 'tenant_isolation'`).Scan(&open, &closed); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Errorf("%d tenant_isolation policies still allow rows when app.tenant_id is unset", open)
	}
	if closed == 0 {
		t.Fatal("no fail-closed tenant_isolation predicate")
	}

	var groupsForced bool
	if err := c.QueryRow(ctx, `
		SELECT bool_and(c.relrowsecurity AND c.relforcerowsecurity)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname IN ('groups', 'group_members')`).Scan(&groupsForced); err != nil {
		t.Fatal(err)
	}
	if !groupsForced {
		t.Error("groups and group_members must have ENABLE and FORCE row level security")
	}

	var appLogin, workerBypass bool
	var workerExists bool
	if err := c.QueryRow(ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = 'quikticket_app'`).Scan(&appLogin); err != nil {
		t.Fatal(err)
	}
	if appLogin {
		t.Error("quikticket_app must be NOLOGIN; LOGIN comes from deploy config")
	}
	if err := c.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker'),
		       COALESCE((SELECT rolbypassrls FROM pg_roles WHERE rolname = 'quikticket_worker'), false)`).Scan(&workerExists, &workerBypass); err != nil {
		t.Fatal(err)
	}
	if !workerExists || !workerBypass {
		t.Error("quikticket_worker must exist and BYPASSRLS for cross-tenant jobs")
	}
	var granted bool
	if err := c.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_auth_members m
			JOIN pg_roles w ON w.oid = m.roleid AND w.rolname = 'quikticket_worker'
			JOIN pg_roles a ON a.oid = m.member AND a.rolname = 'quikticket_app'
		)`).Scan(&granted); err != nil {
		t.Fatal(err)
	}
	if granted {
		t.Error("quikticket_worker must not be granted to quikticket_app")
	}
}

// TestRLSIgnoresAppFilters: with the tenant GUC set (what RunInTenantTx
// does), an unfiltered SELECT returns exactly the tenant's rows on every
// protected table — a forgotten WHERE can leak nothing.
func TestRLSIgnoresAppFilters(t *testing.T) {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, adminDSN(t))
	if err != nil {
		t.Skipf("postgres unreachable: %v", err)
	}
	defer c.Close(ctx)

	var tenantID string
	if err := c.QueryRow(ctx, `SELECT id FROM tenants WHERE slug='demo'`).Scan(&tenantID); err != nil {
		t.Skipf("demo tenant missing (seed not run): %v", err)
	}

	// Ground-truth per-table row counts as the owner, WHERE-filtered.
	// One REPEATABLE READ snapshot covers both the counts and the scoped
	// reads below: parallel test packages (ai embeds, notify fanout) write
	// to the shared dev database mid-suite, and without a stable snapshot
	// their inserts drift the counts into false "policy drifted" failures.
	type pair struct {
		tbl  string
		want int64
	}
	if _, err := c.Exec(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ`); err != nil {
		t.Fatalf("begin snapshot: %v", err)
	}
	tables := protectedTables(t, c)
	wants := make([]pair, 0, len(tables))
	for _, tbl := range tables {
		var n int64
		q := `SELECT count(*) FROM ` + tbl + ` WHERE tenant_id = $1::uuid`
		if err := c.QueryRow(ctx, q, tenantID).Scan(&n); err != nil {
			t.Fatalf("owner count %s: %v", tbl, err)
		}
		wants = append(wants, pair{tbl, n})
	}

	if _, err := c.Exec(ctx, `SET LOCAL ROLE quikticket_app`); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if _, err := c.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		t.Fatal(err)
	}
	for _, w := range wants {
		var got int64
		if err := c.QueryRow(ctx, "SELECT count(*) FROM "+w.tbl).Scan(&got); err != nil {
			t.Fatalf("scoped count %s: %v", w.tbl, err)
		}
		if got != w.want {
			t.Errorf("%s: unfiltered scoped read saw %d rows, want %d — filter or policy drifted", w.tbl, got, w.want)
		}
	}

	// The WITH CHECK half: writing another tenant's row is refused even when
	// the INSERT would otherwise be valid.
	var tag string
	err = c.QueryRow(ctx, `
		INSERT INTO ticket_ratings (tenant_id, ticket_id, rater_id, score)
		SELECT '11111111-1111-1111-1111-111111111111', t.id, t.requester_id, 5
		FROM tickets t WHERE t.requester_id IS NOT NULL LIMIT 1
		RETURNING id`).Scan(&tag)
	if err == nil {
		t.Error("cross-tenant INSERT was accepted; WITH CHECK must reject it")
	}
	if _, err := c.Exec(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}
