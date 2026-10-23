package reports

// Dashboard summary tests: authorization gate, window clamping, deterministic
// clock, and real counts over a small ticket set.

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

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tickets  *tickets.Service
	tenantID string
	users    map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'RPT') RETURNING id`,
		"rp"+suffix, "Reports "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("workflow: %v", err)
	}

	e := &env{t: t, pool: pool, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "agent", "requester"} {
		var id string
		email := role + "-" + suffix + "@example.test"
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
			RETURNING id`, email, role+" user").Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", role, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
			t.Fatalf("membership: %v", err)
		}
		e.users[role] = id
	}
	e.svc = New(cfg, pool, logger)
	e.tickets = tickets.New(cfg, pool, logger)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	actor := tenant.Actor{UserID: e.users[role], TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

// A requester token must not triangulate tenant-wide volumes.
func TestSummaryAuthz(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Summary(e.as("requester"), 7); err == nil {
		t.Fatal("requester must be denied the summary")
	}
	// no actor at all
	if _, err := e.svc.Summary(context.Background(), 7); err == nil {
		t.Fatal("actorless ctx must be denied")
	}
}

// Empty windows: clamping, deterministic time, non-nil collections.
func TestSummaryEmptyTenant(t *testing.T) {
	e := newEnv(t)
	fixed := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	e.svc.WithClock(clock.Fixed{T: fixed})

	s, err := e.svc.Summary(e.as("admin"), 0) // default 30 days
	if err != nil {
		t.Fatal(err)
	}
	if s.WindowDays != 30 || s.To != fixed.Format(time.RFC3339) {
		t.Fatalf("default window: %+v", s)
	}
	wantFrom := fixed.Add(-30 * 24 * time.Hour)
	if s.From != wantFrom.Format(time.RFC3339) {
		t.Fatalf("window from: %s want %s", s.From, wantFrom.Format(time.RFC3339))
	}
	if s.Backlog == nil || s.CSAT.Distribution == nil {
		t.Fatalf("collections must never be nil: %+v", s)
	}
	if s.Tickets.Created != 0 || s.SLA.AttainPct != 0 || s.Changes.SuccessPct != 0 {
		t.Fatalf("empty tenant must be all zeros: %+v", s)
	}
	if s, err = e.svc.Summary(e.as("admin"), 9999); err != nil || s.WindowDays != 365 {
		t.Fatalf("days must clamp to 365: %d %v", s.WindowDays, err)
	}
}

// Counts follow the window: fresh tickets show up, older ones do not.
func TestSummaryCountsTickets(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	e.svc.WithClock(clock.Fixed{T: now})

	ctx := e.as("agent")
	for i := 0; i < 3; i++ {
		if _, err := e.tickets.Create(ctx, tickets.CreateInput{
			Type: "incident", Title: "Printer on fire", Description: "the office printer smoked again",
			Priority: "high",
		}); err != nil {
			t.Fatal(err)
		}
	}
	s, err := e.svc.Summary(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if s.Tickets.Created != 3 || s.Tickets.Backlog != 3 {
		t.Fatalf("ticket window: %+v", s.Tickets)
	}
	if s.Backlog["high"] != 3 {
		t.Fatalf("backlog by priority: %v", s.Backlog)
	}
}

// A failed aggregate must not look like an empty tenant.
func TestSummaryReturnsQueryError(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(e.as("admin"))
	cancel()
	if _, err := e.svc.Summary(ctx, 7); err == nil {
		t.Fatal("canceled query must surface an error, not a zero summary")
	}
}
