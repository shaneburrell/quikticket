package authn

// Credential activity timestamps are display data, but writing them on every
// request is pure write amplification — while the throttle must never swallow
// the touch that makes a fresh session the "most recent" one (ChangePassword
// relies on that ordering). This guards all three edges: the first touch
// writes, the window skips, and time passing resumes writes.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type movableClock struct{ t time.Time }

func (m *movableClock) Now() time.Time { return m.t }

func TestTouchCredentialThrottle(t *testing.T) {
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Env = "dev"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strings.ReplaceAll(uuid.NewString()[:10], "-", "")
	var userID, tenantID string
	hash, err := HashPassword("touch-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Touch', $2) RETURNING id`,
		"touch-"+suffix+"@example.test", hash).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name) VALUES ($1, 'Touch') RETURNING id`, "tc"+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'agent')`, tenantID, userID); err != nil {
		t.Fatal(err)
	}

	svc := NewService(cfg, pool, logger)
	cl := &movableClock{t: time.Now().UTC()}
	svc.WithClock(cl)

	sessID, err := svc.ident().CreateSession(ctx, tenantID, userID,
		HashToken(uuid.NewString()), HashToken("c"), "1.2.3.4", "probe", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	actor := tenant.Actor{UserID: userID, TenantID: tenantID, Role: tenant.RoleAdmin, Email: "touch@example.test", Via: "token"}
	ctx = tenant.WithActor(ctx, actor)
	_, tokID, err := svc.MintToken(ctx, actor, "touch-probe", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	since := func(table, col, id string) time.Time {
		t.Helper()
		var seen time.Time
		if err := pool.QueryRow(ctx, `SELECT `+col+` FROM `+table+` WHERE id = $1`, id).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		return seen
	}

	first := since("sessions", "last_seen_at", sessID)
	svc.TouchCredential(ctx, sessID, tokID)
	t1 := since("sessions", "last_seen_at", sessID)
	if !t1.After(first) {
		t.Fatalf("first touch must write: %v !> %v", t1, first)
	}

	for i := 0; i < 5; i++ {
		cl.t = cl.t.Add(5 * time.Second)
		svc.TouchCredential(ctx, sessID, tokID)
	}
	if t2 := since("sessions", "last_seen_at", sessID); !t2.Equal(t1) {
		t.Fatalf("touches inside the window must skip: %v != %v", t2, t1)
	}

	cl.t = cl.t.Add(61 * time.Second)
	svc.TouchCredential(ctx, sessID, tokID)
	if t3 := since("sessions", "last_seen_at", sessID); !t3.After(t1) {
		t.Fatalf("touch after the window must write: %v !> %v", t3, t1)
	}
}
