package authn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestApplyPasswordChangeMismatch(t *testing.T) {
	hash, err := HashPassword("correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyPasswordChange(hash, "wrong-password", "a-new-secret"); !errors.Is(err, ErrPasswordMismatch) {
		t.Fatalf("mismatch: got %v", err)
	}
	if _, err := applyPasswordChange(hash, "correct-horse", "short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Fatalf("short: got %v", err)
	}
	next, err := applyPasswordChange(hash, "correct-horse", "a-new-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("a-new-secret", next) {
		t.Fatal("new hash does not verify")
	}
}

func TestTOTPVector(t *testing.T) {
	// RFC 6238 appendix B, SHA1, secret ASCII "12345678901234567890", T = 59.
	secret := []byte("12345678901234567890")
	if got := totpCode(secret, uint64(59/30)); got != "287082" {
		t.Fatalf("totp(59) = %s, want 287082", got)
	}
	if got := totpCode(secret, uint64(1111111109/30)); got != "081804" {
		t.Fatalf("totp(1111111109) = %s, want 081804", got)
	}
}

func TestPasswordResetAndMFADisabledWithoutDB(t *testing.T) {
	svc := &Service{
		cfg:    &config.Config{},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		clock:  stubClock{t: time.Unix(1_700_000_000, 0)},
	}
	if err := svc.RequestPasswordReset(context.Background(), "ada@example.test"); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("reset request: %v", err)
	}
	if err := svc.ConfirmPasswordReset(context.Background(), "tok", "long-enough-password"); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("reset confirm: %v", err)
	}
	if _, _, err := svc.EnrollMFA(context.Background(), "user", "ada@example.test"); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("enroll: %v", err)
	}
	if err := svc.ConfirmMFA(context.Background(), "user", "123456"); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("confirm: %v", err)
	}
	if err := svc.SetAvatarURL(context.Background(), "user", "/avatars/a.png"); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("avatar: %v", err)
	}
}

func TestResetURLIsNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := &config.Config{Env: "production", PublicURL: "https://qt.example"}
	cfg.Flags.PasswordReset = true
	cfg.SMTP.Host = "127.0.0.1"
	cfg.SMTP.Port = 1
	svc := &Service{cfg: cfg, logger: logger, clock: stubClock{t: time.Unix(1_700_000_000, 0)}}
	ctx := WithRequestID(context.Background(), "req-reset-1")
	if err := svc.RequestPasswordReset(ctx, "not-an-email"); err != nil {
		t.Fatal(err)
	}
	const token = "super-secret-reset-token"
	svc.sendResetMail(notify.NewMailer(cfg), repo.User{ID: "user-1", Email: "ada@example.test"}, token, "req-reset-1")
	out := buf.String()
	for _, secret := range []string{token, "reset-password", "ada@example.test"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log contains %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "req-reset-1") {
		t.Fatalf("missing request id: %s", out)
	}
}

func TestProfileAndTokensRequireTheContextActor(t *testing.T) {
	cfg := &config.Config{}
	cfg.Flags.MFA = true
	cfg.Flags.Avatars = true
	svc := &Service{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), clock: stubClock{t: time.Unix(1, 0)}}

	if _, err := svc.UpdateProfile(context.Background(), "user", ProfileInput{DisplayName: "Ada"}); !errors.Is(err, authz.ErrNoActor) {
		t.Fatalf("missing actor: %v", err)
	}
	ctx := tenant.WithActor(context.Background(), tenant.Actor{UserID: "actor", TenantID: "tenant-1", Role: tenant.RoleAgent})
	if _, err := svc.UpdateProfile(ctx, "other", ProfileInput{DisplayName: "Ada"}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("other user: %v", err)
	}
	if _, err := svc.ListSessions(context.Background(), "actor", ""); !errors.Is(err, authz.ErrNoActor) {
		t.Fatalf("sessions: %v", err)
	}
	if _, _, err := svc.MintToken(ctx, tenant.Actor{UserID: "actor", TenantID: "tenant-1"}, "probe", nil, nil); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent mint: %v", err)
	}
	if _, err := svc.CreateInvite(ctx, "new@example.test", tenant.RoleRequester); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent invite: %v", err)
	}
}

type stubClock struct{ t time.Time }

func (s stubClock) Now() time.Time { return s.t }
