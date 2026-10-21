package onboarding

// The checklist's entire value proposition is that it is derived, not stored
// — so the test is really one question asked from several angles: does each
// probe flip exactly when the underlying reality changes, and does nobody
// below user:invite get to read it?

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tenantID string
	suffix   string
	admin    context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'ONB') RETURNING id`,
		"on"+suffix, "Wizard "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) })
	var adminID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'First Admin', 'x') RETURNING id`,
		"admin-"+suffix+"@example.test").Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'admin')`, tenantID, adminID); err != nil {
		t.Fatal(err)
	}
	actor := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: "admin"}
	return &env{t: t, pool: pool, tenantID: tenantID, suffix: suffix, svc: New(pool),
		admin: authz.WithGrant(tenant.WithActor(ctx, actor), authz.GrantFor(actor, nil))}
}

func (e *env) item(key string) Item {
	e.t.Helper()
	st, err := e.svc.Status(e.admin)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range st.Items {
		if it.Key == key {
			return it
		}
	}
	e.t.Fatalf("no checklist item %q", key)
	return Item{}
}

func TestChecklistTracksReality(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// A lone first admin with nothing configured: required items red, and the
	// tenant is emphatically not complete.
	if e.item("people").Done {
		t.Error("one admin alone must not count as a team")
	}
	if e.item("queues").Done || e.item("sla").Done {
		t.Error("fresh tenant cannot have routing/SLA already set up")
	}
	if e.item("knowledge").Done || !e.item("knowledge").Optional {
		t.Error("KB starts empty and stays optional")
	}

	// A pending invite alone flips "people" — the team is on its way, and
	// nobody has to wait for acceptance for the wizard to notice.
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO invites (tenant_id, email, role, token_hash, expires_at)
		 VALUES ($1, $2, 'agent', 'h', now() + interval '7 days')`,
		e.tenantID, "next."+e.suffix+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if !e.item("people").Done {
		t.Error("pending invite must count as people progress")
	}

	if _, err := e.pool.Exec(ctx,
		`INSERT INTO "groups" (tenant_id, name, strategy) VALUES ($1, 'Service Desk', 'round_robin')`,
		e.tenantID); err != nil {
		t.Fatal(err)
	}
	if !e.item("queues").Done {
		t.Error("group created but queues still red")
	}

	// SLA needs both halves — a calendar alone is business hours with no
	// promise attached.
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO sla_calendars (tenant_id, name, timezone, hours)
		 VALUES ($1, 'Business hours', 'UTC', '{}'::jsonb)`, e.tenantID); err != nil {
		t.Fatal(err)
	}
	if e.item("sla").Done {
		t.Error("calendar without policy must not mark SLA done")
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO sla_policies (tenant_id, name, first_response_mins)
		 VALUES ($1, 'first response', 30)`, e.tenantID); err != nil {
		t.Fatal(err)
	}
	if !e.item("sla").Done {
		t.Error("calendar + policy must light SLA up")
	}

	st, err := e.svc.Status(e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Complete {
		t.Errorf("every required item is green but the checklist says incomplete: %+v", st.Items)
	}
	if st.Tenant != "Wizard "+e.suffix {
		t.Errorf("tenant name: %q", st.Tenant)
	}
}

func TestStatusPermissionWall(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var rid string
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'R', 'x') RETURNING id`,
		"req-"+e.suffix+"@example.test").Scan(&rid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'requester')`, e.tenantID, rid); err != nil {
		t.Fatal(err)
	}
	req := tenant.Actor{UserID: rid, TenantID: e.tenantID, Role: "requester"}
	rctx := authz.WithGrant(tenant.WithActor(ctx, req), authz.GrantFor(req, nil))
	if _, err := e.svc.Status(rctx); err == nil {
		t.Fatal("requester must not read the onboarding checklist")
	}
}
