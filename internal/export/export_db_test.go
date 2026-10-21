package export

// The bundle is only honest if it provably contains what it claims: real
// tickets with comments, decoded jsonb, the masked webhook secret, and a
// permission wall that even a manager cannot pass — "export everything" is
// an owner-level read, pinned here against real Postgres.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

var stamp = time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tix      *tickets.Service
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'EXP') RETURNING id`,
		"ex"+suffix, "Export "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) })
	var adminID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Export Admin', 'x') RETURNING id`,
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
	actor := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: "admin"}
	tix := tickets.New(cfg, pool, logger)
	return &env{t: t, pool: pool, tenantID: tenantID, suffix: suffix, tix: tix,
		svc:   New(pool, clock.Fixed{T: stamp}),
		admin: authz.WithGrant(tenant.WithActor(ctx, actor), authz.GrantFor(actor, nil))}
}

func TestTenantExportContents(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	tkt, err := e.tix.Create(e.admin, tickets.CreateInput{
		Type: "incident", Title: "Export this ticket",
		Custom: map[string]any{"site": "emea"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.tix.AddComment(e.admin, tkt.ID, "a work note", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO webhook_endpoints (tenant_id, name, url, secret, events)
		 VALUES ($1, 'hook', 'http://127.0.0.1:9/x', 'topsigningsecret', '{}')`, e.tenantID); err != nil {
		t.Fatal(err)
	}

	b, err := e.svc.Tenant(e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !b.ExportedAt.Equal(stamp) {
		t.Errorf("exported_at must come from the injected clock: %v", b.ExportedAt)
	}
	if b.Counts["tickets"] != 1 || b.Counts["ticket_comments"] != 1 {
		t.Errorf("counts: %v", b.Counts)
	}
	row := b.Data["tickets"][0]
	if row["title"] != "Export this ticket" {
		t.Errorf("ticket row: %v", row["title"])
	}
	// jsonb must arrive decoded, not as base64 or an opaque string.
	custom, ok := row["custom_fields"].(map[string]any)
	if !ok || custom["site"] != "emea" {
		t.Errorf("custom_fields jsonb not decoded: %#v", row["custom_fields"])
	}
	// The signing secret is masked; only has_secret survives.
	hook := b.Data["webhook_endpoints"][0]
	if _, leaked := hook["secret"]; leaked {
		t.Error("webhook secret leaked into the export")
	}
	if hook["has_secret"] != true {
		t.Errorf("has_secret: %v", hook["has_secret"])
	}
	// Declared slices always exist, even empty, so consumers can trust keys.
	if b.Data["problem_records"] == nil || len(b.Data["problem_records"]) != 0 {
		t.Errorf("empty slices must be present as []: %v", b.Data["problem_records"])
	}
	// members carries the admin with an email — the bundle must identify people.
	if b.Counts["members"] != 1 || b.Data["members"][0]["email"] == nil {
		t.Errorf("members: %v", b.Data["members"])
	}
	_ = ctx
}

func TestTenantExportPermissionWall(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, role := range []string{"manager", "agent", "requester"} {
		var uid string
		if err := e.pool.QueryRow(ctx,
			`INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
			role+"-"+e.suffix+"@example.test", "Test "+role).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`,
			e.tenantID, uid, role); err != nil {
			t.Fatal(err)
		}
		a := tenant.Actor{UserID: uid, TenantID: e.tenantID, Role: role}
		rctx := authz.WithGrant(tenant.WithActor(ctx, a), authz.GrantFor(a, nil))
		if _, err := e.svc.Tenant(rctx); err == nil {
			t.Errorf("%s must not export the tenant", role)
		}
	}
}
