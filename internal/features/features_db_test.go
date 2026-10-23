package features

// A flag that gates nothing is theater. These tests prove the flag does work:
// defaults apply without rows, overrides stick, unknown keys are refused,
// the toggle is owner-only — and the ai service actually refuses when
// ai_suggestions is flipped off (the seam wired in internal/cli).

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type env struct {
	t        *testing.T
	cfg      *config.Config
	pool     *pgxpool.Pool
	svc      *Service
	tenantID string
	suffix   string
	admin    context.Context
	agent    context.Context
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'FLT') RETURNING id`,
		"fl"+suffix, "Flags "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) })

	mk := func(role, name string) context.Context {
		var uid string
		if err := pool.QueryRow(ctx,
			`INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
			role+"-"+suffix+"@example.test", name).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, uid, role); err != nil {
			t.Fatal(err)
		}
		a := tenant.Actor{UserID: uid, TenantID: tenantID, Role: role}
		return authz.WithGrant(tenant.WithActor(ctx, a), authz.GrantFor(a, nil))
	}
	return &env{t: t, cfg: cfg, pool: pool, tenantID: tenantID, suffix: suffix,
		svc: New(pool), admin: mk("admin", "Flag Admin"), agent: mk("agent", "Flag Agent")}
}

func find(views []View, key string) View {
	for _, v := range views {
		if v.Key == key {
			return v
		}
	}
	return View{}
}

func TestDefaultsThenOverride(t *testing.T) {
	e := newEnv(t)
	views, err := e.svc.List(e.admin)
	if err != nil {
		t.Fatal(err)
	}
	v := find(views, AISuggestions)
	if v.Key == "" || !v.Enabled || v.Overridden {
		t.Fatalf("default state wrong: %+v", v)
	}
	if err := e.svc.Set(e.admin, AISuggestions, false, "saving tokens"); err != nil {
		t.Fatal(err)
	}
	views, _ = e.svc.List(e.admin)
	v = find(views, AISuggestions)
	if v.Enabled || !v.Overridden {
		t.Fatalf("override did not stick: %+v", v)
	}
	if e.svc.Enabled(e.admin, AISuggestions) {
		t.Error("Enabled must honor the override")
	}
	// Agent SEES the state (the UI needs it) but cannot set it.
	views, err = e.svc.List(e.agent)
	if err != nil {
		t.Fatal(err)
	}
	if find(views, AISuggestions).Enabled {
		t.Error("agent must see the same tenant state")
	}
	var denied authz.ErrDenied
	if err := e.svc.Set(e.agent, AISuggestions, true, ""); !errors.As(err, &denied) {
		t.Errorf("agent may not toggle flags: %v", err)
	}
}

func TestUnknownKeyRefused(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.Set(e.admin, "made_up_flag", true, ""); !errors.Is(err, ErrUnknownFlag) {
		t.Fatalf("unknown key must be refused, got %v", err)
	}
	// And never stored — no orphan rows for registry-unknown keys.
	over, err := repo.NewFeatureFlags(e.pool).ListOverrides(context.Background(), e.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if len(over) != 0 {
		t.Errorf("unknown key leaked a row: %+v", over)
	}
}

func TestSensitiveFlagFailsClosed(t *testing.T) {
	s := New(nil)
	if s.Enabled(context.Background(), AISuggestions) {
		t.Fatal("missing actor must not report ai_suggestions on")
	}
	e := newEnv(t)
	ctx, cancel := context.WithCancel(e.admin)
	cancel()
	if e.svc.Enabled(ctx, AISuggestions) {
		t.Fatal("database error must not report ai_suggestions on")
	}
}

func TestSetWritesAudit(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.Set(e.admin, AISuggestions, false, "off"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_log
		WHERE tenant_id = $1 AND action = 'feature.set' AND entity = 'feature_flag'`,
		e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}

// The end-to-end refusal lives in internal/ai (gate_test.go): the ai package
// tests its gate seam with a stub, so neither package imports the other's
// test code and the import graph stays a DAG.
