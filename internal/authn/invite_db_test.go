package authn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestCreateInviteSupersedesPending(t *testing.T) {
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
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
	hash, err := HashPassword("invite-admin-pass")
	if err != nil {
		t.Fatal(err)
	}
	email := "invite-admin-" + suffix + "@example.test"
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Inviter', $2) RETURNING id`,
		email, hash).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenants (slug, name) VALUES ($1, 'Invites') RETURNING id`, "iv"+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, 'admin')`, tenantID, userID); err != nil {
		t.Fatal(err)
	}

	actor := tenant.Actor{
		UserID: userID, TenantID: tenantID, Role: tenant.RoleAdmin, Email: email, Via: "session",
	}
	ctx = tenant.WithActor(ctx, actor)
	svc := NewService(cfg, pool, logger).WithClock(stubClock{t: time.Now().UTC()})
	target := "guest-" + suffix + "@example.test"

	first, err := svc.CreateInvite(ctx, target, tenant.RoleRequester)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.CreateInvite(ctx, target, tenant.RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	if first.Token == second.Token || first.ID == second.ID {
		t.Fatal("replacement invite reused the previous token")
	}
	ident := repo.NewIdentity(pool)
	if _, _, _, err := ident.LookupInvite(ctx, HashToken(first.Token)); !errors.Is(err, repo.ErrTokenRevoked) {
		t.Fatalf("superseded invite still usable: %v", err)
	}
	gotTenant, gotEmail, gotRole, err := ident.LookupInvite(ctx, HashToken(second.Token))
	if err != nil {
		t.Fatal(err)
	}
	if gotTenant != tenantID || gotEmail != target || gotRole != tenant.RoleAgent {
		t.Fatalf("replacement invite = %s %s %s", gotTenant, gotEmail, gotRole)
	}
	var audits int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM auth_audit
		WHERE tenant_id = $1 AND action = 'invite.create' AND outcome = 'ok'`, tenantID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("invite audit rows = %d, want 2", audits)
	}
}
