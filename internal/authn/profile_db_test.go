package authn

import (
	"context"
	"encoding/base32"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestProfilePasswordSessionsDB(t *testing.T) {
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
	cfg.Env = "dev"
	cfg.SMTP.Host = ""
	cfg.Flags.PasswordReset = true
	cfg.Flags.MFA = true
	cfg.Flags.Avatars = true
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

	now := time.Now().UTC()
	svc := NewService(cfg, pool, logger).WithClock(stubClock{t: now})
	suffix := strings.ReplaceAll(uuid.NewString()[:12], "-", "")
	email := "profile-" + suffix + "@example.test"
	hash, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Pat', $2) RETURNING id`,
		email, hash).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	slug := "pa" + suffix
	if len(slug) > 20 {
		slug = slug[:20]
	}
	var tenantID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenants (slug, name) VALUES ($1, 'Profile') RETURNING id`, slug).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, 'agent')`, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	ctx = tenant.WithActor(ctx, tenant.Actor{
		UserID: userID, TenantID: tenantID, Role: tenant.RoleAgent, Via: "session", Email: email,
	})

	user, err := svc.UpdateProfile(ctx, userID, ProfileInput{
		DisplayName: "Pat Example",
		Title:       "Agent",
		Phone:       "+1 555 0100",
		Locale:      "en-GB",
		Timezone:    "Europe/London",
	})
	if err != nil {
		t.Fatal(err)
	}
	if user.DisplayName != "Pat Example" || user.Title != "Agent" || user.Phone != "+1 555 0100" || user.Locale != "en-GB" || user.Timezone != "Europe/London" {
		t.Fatalf("profile = %+v", user)
	}
	if _, err := svc.UpdateProfile(ctx, userID, ProfileInput{DisplayName: "  "}); !errors.Is(err, ErrDisplayNameRequired) {
		t.Fatalf("blank name: %v", err)
	}

	current, currentToken := insertSessionToken(t, ctx, pool, tenantID, userID)
	_, staleToken := insertSessionToken(t, ctx, pool, tenantID, userID)
	svc.TouchCredential(ctx, current, "")
	changeCtx := tenant.WithActor(ctx, tenant.Actor{
		UserID: userID, TenantID: tenantID, Via: "session",
	})
	if err := svc.ChangePassword(ctx, userID, "not-the-password", "another-secret-1"); !errors.Is(err, ErrPasswordMismatch) {
		t.Fatalf("mismatch: %v", err)
	}
	if err := svc.ChangePassword(changeCtx, userID, "correct-horse-battery", "another-secret-1"); err != nil {
		t.Fatal(err)
	}
	requireSessionValid(t, ctx, pool, currentToken)
	requireSessionRevoked(t, ctx, pool, staleToken)
	reloaded, err := repo.NewIdentity(pool).UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("another-secret-1", reloaded.PasswordHash) {
		t.Fatal("stored hash does not match the new password")
	}

	other := insertSession(t, ctx, pool, tenantID, userID)
	views, err := svc.ListSessions(ctx, userID, current)
	if err != nil {
		t.Fatal(err)
	}
	if len(views) < 2 {
		t.Fatalf("sessions = %d, want at least 2", len(views))
	}
	var sawCurrent bool
	for _, v := range views {
		if v.ID == current && v.Current {
			sawCurrent = true
		}
		if v.ID == current && !v.Current {
			t.Fatal("current session was not marked")
		}
	}
	if !sawCurrent {
		t.Fatal("current session missing from the list")
	}
	if err := svc.RevokeOtherSession(ctx, userID, current, current); !errors.Is(err, ErrCurrentSession) {
		t.Fatalf("revoke current: %v", err)
	}
	if err := svc.RevokeOtherSession(ctx, userID, current, other); err != nil {
		t.Fatal(err)
	}
	views, err = svc.ListSessions(ctx, userID, current)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.ID == other {
			t.Fatal("revoked session still listed")
		}
	}

	stranger := insertSession(t, ctx, pool, tenantID, userID)
	// Move the stranger session onto a second user so the first cannot revoke it.
	var otherUser string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Other', 'x') RETURNING id`,
		"other-"+suffix+"@example.test").Scan(&otherUser); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, otherUser)
	})
	if _, err := pool.Exec(ctx, `UPDATE sessions SET user_id = $2 WHERE id = $1`, stranger, otherUser); err != nil {
		t.Fatal(err)
	}
	if err := svc.RevokeOtherSession(ctx, userID, current, stranger); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("revoke stranger: %v", err)
	}

	if err := svc.RequestPasswordReset(ctx, email); err != nil {
		t.Fatal(err)
	}
	var hash1 string
	if err := pool.QueryRow(ctx, `
		SELECT token_hash FROM password_resets WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&hash1); err != nil {
		t.Fatal(err)
	}
	if err := svc.RequestPasswordReset(ctx, email); err != nil {
		t.Fatal(err)
	}
	var hash2 string
	if err := pool.QueryRow(ctx, `
		SELECT token_hash FROM password_resets WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&hash2); err != nil {
		t.Fatal(err)
	}
	if hash1 != hash2 {
		t.Fatal("repeat reset inside the coalesce window replaced the fresh link")
	}
	svc.WithClock(stubClock{t: now.Add(3 * time.Minute)})
	if err := svc.RequestPasswordReset(ctx, email); err != nil {
		t.Fatal(err)
	}
	var hash3 string
	if err := pool.QueryRow(ctx, `
		SELECT token_hash FROM password_resets WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&hash3); err != nil {
		t.Fatal(err)
	}
	if hash3 == hash1 {
		t.Fatal("reset after the coalesce window kept the old link")
	}
	svc.WithClock(stubClock{t: now})
	raw := "reset-token-" + suffix
	if err := repo.NewIdentity(pool).InsertPasswordReset(ctx, userID, HashToken(raw), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, resetSessionToken := insertSessionToken(t, ctx, pool, tenantID, userID)
	if err := svc.ConfirmPasswordReset(ctx, raw, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	requireSessionRevoked(t, ctx, pool, currentToken)
	requireSessionRevoked(t, ctx, pool, resetSessionToken)
	reloaded, err = repo.NewIdentity(pool).UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("replacement-password", reloaded.PasswordHash) {
		t.Fatal("reset did not replace the password")
	}
	if err := svc.ConfirmPasswordReset(ctx, raw, "replacement-password"); !errors.Is(err, ErrResetToken) {
		t.Fatalf("reuse token: %v", err)
	}

	secret, otpauth, err := svc.EnrollMFA(ctx, userID, email)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(otpauth, secret) {
		t.Fatalf("otpauth %q missing secret", otpauth)
	}
	var rawSecret string
	if err := pool.QueryRow(ctx, `SELECT secret FROM auth_factors WHERE user_id = $1`, userID).Scan(&rawSecret); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawSecret, secret) {
		t.Fatalf("plaintext totp seed stored: %s", rawSecret)
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	code := totpCode(key, uint64(now.Unix()/30))
	if err := svc.ConfirmMFA(ctx, userID, code); err != nil {
		t.Fatal(err)
	}
	_, enabled, err := repo.NewIdentity(pool).AuthFactor(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("factor was not enabled")
	}

	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", ""); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("login without code: %v", err)
	}
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", "000000"); !errors.Is(err, ErrMFACode) {
		t.Fatalf("login bad code: %v", err)
	}
	code = totpCode(key, uint64(now.Unix()/30))
	signedIn, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", code)
	if err != nil {
		t.Fatal(err)
	}
	if signedIn.Actor.UserID != userID {
		t.Fatalf("mfa login actor = %s", signedIn.Actor.UserID)
	}

	if _, _, err := svc.EnrollMFA(ctx, userID, email); !errors.Is(err, ErrPasswordMismatch) {
		t.Fatalf("replacement without proof: %v", err)
	}
	if _, _, err := svc.EnrollMFA(ctx, userID, email, "wrong proof"); !errors.Is(err, ErrPasswordMismatch) {
		t.Fatalf("replacement with bad proof: %v", err)
	}
	replacement, replacementURL, err := svc.EnrollMFA(ctx, userID, email, "replacement-password")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(replacementURL, replacement) {
		t.Fatalf("replacement otpauth %q missing secret", replacementURL)
	}
	active, enabled, err := repo.NewIdentity(pool).AuthFactor(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("active factor disabled before confirmation")
	}
	mustOpenFactor(t, cfg, active, secret)
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", ""); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("replacement disabled login MFA: %v", err)
	}
	nextStepCode := totpCode(key, uint64(now.Unix()/30)+1)
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", nextStepCode); err != nil {
		t.Fatalf("active code rejected while replacement pending: %v", err)
	}

	replacementKey, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(replacement)
	if err != nil {
		t.Fatal(err)
	}
	replacementCode := totpCode(replacementKey, uint64(now.Unix()/30))
	if err := svc.ConfirmMFA(ctx, userID, replacementCode); err != nil {
		t.Fatal(err)
	}
	active, enabled, err = repo.NewIdentity(pool).AuthFactor(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("replacement was not enabled")
	}
	mustOpenFactor(t, cfg, active, replacement)
	if code != replacementCode {
		if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", code); !errors.Is(err, ErrMFACode) {
			t.Fatalf("old code accepted after replacement: %v", err)
		}
	}
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", replacementCode); err != nil {
		t.Fatalf("replacement code rejected: %v", err)
	}
	svc.totpSeen.reset(userID)
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", replacementCode); !errors.Is(err, ErrMFACode) {
		t.Fatalf("replayed totp code across a fresh process guard: %v", err)
	}
	third, _, err := svc.EnrollMFA(ctx, userID, email, replacementCode)
	if err != nil {
		t.Fatalf("replacement using current TOTP proof: %v", err)
	}
	if third == "" {
		t.Fatal("replacement using current TOTP returned no secret")
	}
	active, enabled, err = repo.NewIdentity(pool).AuthFactor(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("TOTP-proved replacement disabled the active factor")
	}
	mustOpenFactor(t, cfg, active, replacement)

	cfg.Flags.MFA = false
	if _, err := svc.Login(ctx, email, "replacement-password", slug, "127.0.0.1", "test", ""); err != nil {
		t.Fatalf("flag off still requires a code: %v", err)
	}
	cfg.Flags.MFA = true

	if err := svc.SetAvatarURL(ctx, userID, "/avatars/pat.png"); err != nil {
		t.Fatal(err)
	}

	res, err := svc.SessionForEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionToken == "" || res.Actor.UserID != userID {
		t.Fatalf("oidc session = %+v", res.Actor)
	}
}

func insertSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID, userID string) string {
	t.Helper()
	id, _ := insertSessionToken(t, ctx, pool, tenantID, userID)
	return id
}

func insertSessionToken(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID, userID string) (string, string) {
	t.Helper()
	token := uuid.NewString()
	id, err := repo.NewIdentity(pool).CreateSession(ctx, tenantID, userID, HashToken(token), HashToken(uuid.NewString()), "127.0.0.1", "test", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return id, token
}

func requireSessionValid(t *testing.T, ctx context.Context, pool *pgxpool.Pool, token string) {
	t.Helper()
	if _, err := repo.NewIdentity(pool).SessionByToken(ctx, HashToken(token)); err != nil {
		t.Fatalf("session token should remain valid: %v", err)
	}
}

func mustOpenFactor(t *testing.T, cfg *config.Config, stored, want string) {
	t.Helper()
	if stored == want || strings.Contains(stored, want) {
		t.Fatalf("totp seed stored in plaintext: %s", stored)
	}
	got, err := openTOTPSecret(cfg.SessionSecret, stored)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("opened factor = %q, want %q", got, want)
	}
}

func requireSessionRevoked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, token string) {
	t.Helper()
	if _, err := repo.NewIdentity(pool).SessionByToken(ctx, HashToken(token)); !errors.Is(err, repo.ErrSessionExpired) {
		t.Fatalf("session token should be revoked, got %v", err)
	}
}
