package imports

// The import seam's promise is "every row gets an honest verdict through the
// same services a human drives" — this proves it on real Postgres: per-row
// statuses, skips that never overwrite, dry runs that truly write nothing,
// and permission checks that do not loosen just because it is bulk.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tenantID string
	suffix   string
	adminID  string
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
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'IMP') RETURNING id`,
		"im"+suffix, "Imports "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) })
	var adminID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Imp Admin', 'x') RETURNING id`,
		"admin-"+suffix+"@example.test").Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'admin')`, tenantID, adminID); err != nil {
		t.Fatal(err)
	}
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatal(err)
	}

	actor := tenant.Actor{UserID: adminID, TenantID: tenantID, Email: "admin-" + suffix + "@example.test", Name: "Imp Admin", Role: "admin"}
	admin := authz.WithGrant(tenant.WithActor(ctx, actor), authz.GrantFor(actor, nil))
	return &env{t: t, pool: pool, tenantID: tenantID, suffix: suffix, adminID: adminID,
		admin: admin, svc: New(cfg, pool, tickets.New(cfg, pool, logger))}
}

func (e *env) statusByLine(rep Report) map[int]string {
	m := map[int]string{}
	for _, r := range rep.Rows {
		m[r.Line] = r.Status
	}
	return m
}

func TestImportUsers(t *testing.T) {
	e := newEnv(t)
	var adminEmail string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT email::text FROM users WHERE id = $1`, e.adminID).Scan(&adminEmail); err != nil {
		t.Fatal(err)
	}
	csv := "email,name,role\n" +
		"fresh." + e.suffix + "@example.test,Fresh Person,agent\n" + // new → invited
		adminEmail + ",Imp Admin,agent\n" + // member → skipped (never demoted, never re-invited)
		"notanemail,,\n" + // bad email → failed
		"badrole." + e.suffix + "@example.test,X,CEO\n" // unknown role → failed

	rep, err := e.svc.ImportUsers(e.admin, strings.NewReader(csv), false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{2: "invited", 3: "skipped", 4: "failed", 5: "failed"}
	got := e.statusByLine(rep)
	for line, w := range want {
		if got[line] != w {
			t.Errorf("line %d: %s, want %s", line, got[line], w)
		}
	}
	if rep.Did != 1 || rep.Skipped != 1 || rep.Failed != 2 || rep.Total != 4 {
		t.Errorf("tally: did=%d skip=%d fail=%d total=%d", rep.Did, rep.Skipped, rep.Failed, rep.Total)
	}

	// The invite really exists, with the CSV's role.
	var role string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT role FROM invites WHERE tenant_id = $1 AND email::text = $2`,
		e.tenantID, "fresh."+e.suffix+"@example.test").Scan(&role); err != nil {
		t.Fatalf("invite not written: %v", err)
	}
	if role != "agent" {
		t.Errorf("invite role: %s", role)
	}
	var link string
	for _, row := range rep.Rows {
		if row.Line == 2 {
			link = row.InviteLink
			continue
		}
		if row.InviteLink != "" {
			t.Errorf("line %d should not carry invite_link", row.Line)
		}
	}
	secret, ok := inviteSecret(link)
	if !ok {
		t.Fatal("invited row missing invite_link")
	}
	var stored string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT token_hash FROM invites WHERE tenant_id = $1 AND email::text = $2`,
		e.tenantID, "fresh."+e.suffix+"@example.test").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != authn.HashToken(secret) {
		t.Fatal("invite_link does not match the stored token hash")
	}

	// Immediate re-run: the fresh address now has a pending invite → skipped.
	rep2, err := e.svc.ImportUsers(e.admin,
		strings.NewReader("email\nfresh."+e.suffix+"@example.test\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Rows[0].Status != "skipped" || !strings.Contains(rep2.Rows[0].Detail, "pending") {
		t.Errorf("pending skip: %+v", rep2.Rows[0])
	}
}

func TestImportUsersDryRunWritesNothing(t *testing.T) {
	e := newEnv(t)
	rep, err := e.svc.ImportUsers(e.admin,
		strings.NewReader("email\ndry."+e.suffix+"@example.test\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows[0].Status != "would_invite" {
		t.Errorf("dry run status: %s", rep.Rows[0].Status)
	}
	if rep.Rows[0].InviteLink != "" {
		t.Error("dry run must not mint an invite link")
	}
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM invites WHERE tenant_id = $1`, e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("dry run wrote %d invites", n)
	}
}

func TestImportUsersPermissionDenied(t *testing.T) {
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
	req := tenant.Actor{UserID: rid, TenantID: e.tenantID, Email: "req-" + e.suffix + "@example.test", Role: "requester"}
	rctx := authz.WithGrant(tenant.WithActor(ctx, req), authz.GrantFor(req, nil))
	if _, err := e.svc.ImportUsers(rctx, strings.NewReader("email\nx@y.z\n"), true); err == nil {
		t.Fatal("requester must not import users")
	} else if !strings.Contains(err.Error(), "user:invite") && !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected permission denial, got %v", err)
	}
}

func TestImportUsersManagerCannotInviteAdmin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var mid string
	email := "mgr-" + e.suffix + "@example.test"
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Mgr', 'x') RETURNING id`,
		email).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'manager')`, e.tenantID, mid); err != nil {
		t.Fatal(err)
	}
	mgr := tenant.Actor{UserID: mid, TenantID: e.tenantID, Email: email, Role: "manager"}
	mctx := authz.WithGrant(tenant.WithActor(ctx, mgr), authz.GrantFor(mgr, nil))

	target := "boss." + e.suffix + "@example.test"
	okEmail := "ok." + e.suffix + "@example.test"
	rep, err := e.svc.ImportUsers(mctx, strings.NewReader(
		"email,role\n"+target+",admin\n"+okEmail+",agent\n"), false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows[0].Status != "failed" || !strings.Contains(rep.Rows[0].Detail, "permissions") {
		t.Fatalf("admin row status %s detail %s", rep.Rows[0].Status, rep.Rows[0].Detail)
	}
	if rep.Rows[0].InviteLink != "" {
		t.Fatal("rejected row must not carry invite_link")
	}
	if rep.Rows[1].Status != "invited" {
		t.Fatalf("agent row status %s detail %s", rep.Rows[1].Status, rep.Rows[1].Detail)
	}
	secret, ok := inviteSecret(rep.Rows[1].InviteLink)
	if !ok {
		t.Fatal("successful import row missing invite_link")
	}
	var n int
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*) FROM invites WHERE tenant_id = $1 AND email::text = $2`, e.tenantID, target).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("admin invite was stored")
	}
	var stored string
	if err := e.pool.QueryRow(ctx,
		`SELECT token_hash FROM invites WHERE tenant_id = $1 AND email::text = $2`, e.tenantID, okEmail).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != authn.HashToken(secret) {
		t.Fatal("invite_link does not match the stored token hash")
	}
}

func inviteSecret(link string) (string, bool) {
	const prefix = "/accept-invite?token="
	if !strings.HasPrefix(link, prefix) {
		return "", false
	}
	secret := strings.TrimPrefix(link, prefix)
	if secret == "" {
		return "", false
	}
	return secret, true
}

func TestImportTickets(t *testing.T) {
	e := newEnv(t)
	var adminEmail string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT email::text FROM users WHERE id = $1`, e.adminID).Scan(&adminEmail); err != nil {
		t.Fatal(err)
	}
	csv := "title,type,priority,description,requester\n" +
		`"Monitor flickers",incident,high,"v2, comma quoted",` + adminEmail + "\n" + // full row
		"typeless row,,,,\n" + // defaults to incident
		"ghost requester,,low,,nobody." + e.suffix + "@example.test\n" + // unknown requester → failed row
		",,low,,\n" + // empty title → failed
		"bad prio,,urgent,,\n" // invalid priority → failed

	rep, err := e.svc.ImportTickets(e.admin, strings.NewReader(csv), false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{2: "created", 3: "created", 4: "failed", 5: "failed", 6: "failed"}
	got := e.statusByLine(rep)
	for line, w := range want {
		if got[line] != w {
			t.Errorf("line %d: %s, want %s", line, got[line], w)
		}
	}

	// Created rows really are tickets: source='import', quoted CSV cell
	// survived the round trip, requester resolved to the member.
	var source, desc, requester string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT source, description, requester_id::text FROM tickets
		 WHERE tenant_id = $1 AND title = 'Monitor flickers'`, e.tenantID).Scan(&source, &desc, &requester); err != nil {
		t.Fatalf("created row missing: %v", err)
	}
	if source != "import" || desc != "v2, comma quoted" || requester != e.adminID {
		t.Errorf("created row: source=%q desc=%q requester=%s", source, desc, requester)
	}

	// Dry run changes nothing.
	before := e.ticketCount()
	if _, err := e.svc.ImportTickets(e.admin,
		strings.NewReader("title\ndry ticket\n"), true); err != nil {
		t.Fatal(err)
	}
	if e.ticketCount() != before {
		t.Fatal("dry run created tickets")
	}
}

func TestCellTruncatesOnRunes(t *testing.T) {
	h := map[string]int{"title": 0}
	long := strings.Repeat("é", maxCellLen+3)
	got := cell([]string{long}, h, "title")
	if len([]rune(got)) != maxCellLen {
		t.Fatalf("rune length %d", len([]rune(got)))
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Fatal("truncated inside a rune")
	}
}

func TestImportValidatesAndIsIdempotent(t *testing.T) {
	e := newEnv(t)
	dry, err := e.svc.ImportTickets(e.admin, strings.NewReader(
		"title,type,priority\n"+
			"ab,incident,low\n"+
			"Not a real type,widget,low\n"+
			"A real incident,incident,low\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	got := e.statusByLine(dry)
	if got[2] != "failed" || got[3] != "failed" || got[4] != "would_create" {
		t.Fatalf("dry-run verdicts: %+v rows=%+v", got, dry.Rows)
	}
	if e.ticketCount() != 0 {
		t.Fatal("dry run wrote tickets")
	}
	live, err := e.svc.ImportTickets(e.admin, strings.NewReader(
		"title,type\nA real incident,incident\n"), false)
	if err != nil || e.statusByLine(live)[2] != "created" {
		t.Fatalf("create: %v %+v", err, live.Rows)
	}
	again, err := e.svc.ImportTickets(e.admin, strings.NewReader(
		"title,type\nA real incident,incident\n"), false)
	if err != nil || e.statusByLine(again)[2] != "skipped" {
		t.Fatalf("rerun: %v %+v", err, again.Rows)
	}
	if e.ticketCount() != 1 {
		t.Fatalf("rerun duplicated tickets: %d", e.ticketCount())
	}
}

func (e *env) ticketCount() int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM tickets WHERE tenant_id = $1`, e.tenantID).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}
