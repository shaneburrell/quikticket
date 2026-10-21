package authn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/config"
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

type stubClock struct{ t time.Time }

func (s stubClock) Now() time.Time { return s.t }
