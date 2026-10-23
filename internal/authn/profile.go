package authn

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

const (
	maxDisplayName = 120
	maxTitle       = 120
	maxPhone       = 40
	maxLocale      = 35
	maxTimezone    = 64
	resetTTL       = time.Hour
	// resetCoalesceWindow keeps a fresh reset link valid when the same account
	// asks again immediately. A later request still replaces it.
	resetCoalesceWindow = 2 * time.Minute
)

type requestIDKey struct{}

// WithRequestID attaches a correlation id that password-reset logs may record.
// The reset URL and token are never logged.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, strings.TrimSpace(id))
}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	if id == "" {
		return "none"
	}
	return id
}

// requireSelf refuses a call whose user id is not the actor on ctx.
func requireSelf(ctx context.Context, userID string) error {
	actor, ok := tenant.FromContext(ctx)
	if !ok || actor.UserID == "" || actor.TenantID == "" {
		return authz.ErrNoActor
	}
	if userID != actor.UserID {
		return authz.ErrDenied{Permission: "self"}
	}
	return nil
}

// Profile errors are safe to show to the caller.
var (
	ErrPasswordMismatch    = errors.New("current password is incorrect")
	ErrPasswordTooShort    = errors.New("password must be at least 10 characters")
	ErrDisplayNameRequired = errors.New("display name is required")
	ErrProfileField        = errors.New("invalid profile field")
	ErrCurrentSession      = errors.New("cannot revoke the current session")
	ErrSessionNotFound     = errors.New("session not found")
	ErrFeatureDisabled     = errors.New("feature disabled")
	ErrResetToken          = errors.New("reset token is invalid or expired")
	ErrMFACode             = errors.New("authenticator code did not match")
	ErrMFARequired         = errors.New("authenticator code required")
	ErrTenantRequired      = errors.New("this account belongs to more than one workspace")
)

// ProfileInput is the editable slice of a user record.
type ProfileInput struct {
	DisplayName string
	Title       string
	Phone       string
	Locale      string
	Timezone    string
}

// SessionView is one of the caller's live sessions.
type SessionView struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenant_id"`
	UserAgent  string    `json:"user_agent"`
	IP         string    `json:"ip"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	CreatedAt  time.Time `json:"created_at"`
	Current    bool      `json:"current"`
}

// UpdateProfile writes display name, title, phone, locale and timezone.
// Display name is required. Empty locale and timezone fall back to en-US and UTC.
func (s *Service) UpdateProfile(ctx context.Context, userID string, in ProfileInput) (repo.User, error) {
	if err := requireSelf(ctx, userID); err != nil {
		return repo.User{}, err
	}
	name := strings.TrimSpace(in.DisplayName)
	if name == "" {
		return repo.User{}, ErrDisplayNameRequired
	}
	title := strings.TrimSpace(in.Title)
	phone := strings.TrimSpace(in.Phone)
	locale := strings.TrimSpace(in.Locale)
	tz := strings.TrimSpace(in.Timezone)
	if locale == "" {
		locale = "en-US"
	}
	if tz == "" {
		tz = "UTC"
	}
	if err := checkProfileField("display name", name, maxDisplayName, false); err != nil {
		return repo.User{}, err
	}
	if err := checkProfileField("title", title, maxTitle, true); err != nil {
		return repo.User{}, err
	}
	if err := checkPhone(phone); err != nil {
		return repo.User{}, err
	}
	if !validLocale(locale) {
		return repo.User{}, fmt.Errorf("%w: locale", ErrProfileField)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return repo.User{}, fmt.Errorf("%w: timezone", ErrProfileField)
	}
	user, err := s.ident().UpdateProfile(ctx, userID, name, title, phone, locale, tz)
	if err != nil {
		return repo.User{}, err
	}
	s.audit(ctx, "", userID, user.Email, "profile.update", "ok", "", "", "", "{}")
	return user, nil
}

func checkProfileField(label, value string, max int, allowEmpty bool) error {
	if value == "" && allowEmpty {
		return nil
	}
	if len(value) > max || hasControl(value) {
		return fmt.Errorf("%w: %s", ErrProfileField, label)
	}
	return nil
}

func checkPhone(phone string) error {
	if phone == "" {
		return nil
	}
	if len(phone) > maxPhone {
		return fmt.Errorf("%w: phone", ErrProfileField)
	}
	for _, r := range phone {
		switch {
		case r >= '0' && r <= '9':
		case r == '+' || r == '-' || r == ' ' || r == '(' || r == ')' || r == '.':
		default:
			return fmt.Errorf("%w: phone", ErrProfileField)
		}
	}
	return nil
}

func validLocale(s string) bool {
	if s == "" || len(s) > maxLocale {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// applyPasswordChange checks the current password and returns a new hash.
// It does not touch the database, so tests can cover a mismatch without one.
func applyPasswordChange(stored, current, next string) (string, error) {
	if !VerifyPassword(current, stored) {
		return "", ErrPasswordMismatch
	}
	if len(next) < 10 {
		return "", ErrPasswordTooShort
	}
	return HashPassword(next)
}

// ChangePassword verifies the current password, stores a new hash, and revokes
// every other session atomically. Callers that have the current session id
// should pass it; cookie-authenticated callers that predate that parameter keep
// the session most recently touched by authentication middleware.
func (s *Service) ChangePassword(ctx context.Context, userID, current, next string, currentSessionID ...string) error {
	if err := requireSelf(ctx, userID); err != nil {
		return err
	}
	user, err := s.ident().UserByID(ctx, userID)
	if err != nil {
		return err
	}
	hash, err := applyPasswordChange(user.PasswordHash, current, next)
	if err != nil {
		return err
	}

	keepID := ""
	if len(currentSessionID) > 0 {
		keepID = strings.TrimSpace(currentSessionID[0])
	}
	if keepID == "" {
		if actor, ok := tenant.FromContext(ctx); ok && actor.Via == "session" {
			keepID, err = s.ident().MostRecentLiveSession(ctx, userID)
			if err != nil && !errors.Is(err, repo.ErrSessionExpired) {
				return err
			}
		}
	}

	err = db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		ident := repo.NewIdentity(q)
		if err := ident.SetPasswordHash(ctx, userID, hash); err != nil {
			return err
		}
		_, err := ident.RevokeOtherUserSessions(ctx, userID, keepID)
		return err
	})
	if err != nil {
		return err
	}
	s.audit(ctx, "", userID, user.Email, "password.change", "ok", "", "", "", "{}")
	return nil
}

// ListSessions returns the caller's live sessions. currentID is marked current
// and is never required to be present (API tokens have no session).
func (s *Service) ListSessions(ctx context.Context, userID, currentID string) ([]SessionView, error) {
	if err := requireSelf(ctx, userID); err != nil {
		return nil, err
	}
	rows, err := s.ident().ListLiveSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]SessionView, 0, len(rows))
	for _, row := range rows {
		out = append(out, SessionView{
			ID: row.ID, TenantID: row.TenantID, UserAgent: row.UserAgent, IP: row.IP,
			ExpiresAt: row.ExpiresAt, LastSeenAt: row.LastSeenAt, CreatedAt: row.CreatedAt,
			Current: currentID != "" && row.ID == currentID,
		})
	}
	return out, nil
}

// RevokeOtherSession revokes one session owned by userID. The caller's own
// session id is refused so a logout of "this browser" stays on the logout route.
func (s *Service) RevokeOtherSession(ctx context.Context, userID, currentID, targetID string) error {
	if err := requireSelf(ctx, userID); err != nil {
		return err
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return ErrSessionNotFound
	}
	if currentID != "" && targetID == currentID {
		return ErrCurrentSession
	}
	ok, err := s.ident().RevokeOwnedSession(ctx, userID, targetID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrSessionNotFound
	}
	s.audit(ctx, "", userID, "", "session.revoke", "ok", "session", "", "", fmt.Sprintf(`{"session_id":%q}`, targetID))
	return nil
}

// RequestPasswordReset stores a one-hour token and queues the link. An unknown
// address is a success, so the route cannot be used to enumerate accounts.
// The reset URL and token are never written to the log. Repeat requests for
// the same account inside resetCoalesceWindow keep the existing link.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	if s.cfg == nil || !s.cfg.Flags.PasswordReset {
		return ErrFeatureDisabled
	}
	// Same line for known, unknown, and coalesced requests. Nothing secret.
	s.logger.Info("password reset requested", "request_id", requestID(ctx))
	// Spend a token generation on every call, including addresses we will not mail,
	// so an early return is not a cheaper path that skips all work.
	burn, err := NewToken(32)
	if err != nil {
		return err
	}
	_ = HashToken(burn)
	email = NormalizeEmail(email)
	if email == "" || !strings.Contains(email, "@") {
		s.burnResetLookup(ctx)
		return nil
	}
	user, err := s.ident().UserByEmail(ctx, email)
	if errors.Is(err, repo.ErrUserUnknown) || (err == nil && !user.IsActive) {
		s.burnResetLookup(ctx)
		return nil
	}
	if err != nil {
		return err
	}
	created, err := s.ident().LatestUnusedPasswordReset(ctx, user.ID)
	if err != nil {
		return err
	}
	if !created.IsZero() && s.clock.Now().Sub(created) < resetCoalesceWindow {
		return nil
	}
	token, err := NewToken(32)
	if err != nil {
		return err
	}
	expires := s.clock.Now().Add(resetTTL)
	if err := db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		return repo.NewIdentity(q).InsertPasswordReset(ctx, user.ID, HashToken(token), expires)
	}); err != nil {
		return err
	}
	s.enqueueResetMail(user, token, requestID(ctx))
	s.audit(ctx, "", user.ID, user.Email, "password.reset.request", "ok", "password", "", "", "{}")
	return nil
}

func (s *Service) burnResetLookup(ctx context.Context) {
	if s.pool == nil {
		return
	}
	_, _ = s.ident().LatestUnusedPasswordReset(ctx, "00000000-0000-0000-0000-000000000000")
}

func (s *Service) enqueueResetMail(user repo.User, token, reqID string) {
	mailer := notify.NewMailer(s.cfg)
	if mailer == nil || !mailer.Configured() {
		return
	}
	go s.sendResetMail(mailer, user, token, reqID)
}

func (s *Service) sendResetMail(mailer *notify.Mailer, user repo.User, token, reqID string) {
	base := ""
	if s.cfg != nil {
		base = strings.TrimSpace(s.cfg.Notify.BaseURL)
		if base == "" {
			base = s.cfg.PublicURL
		}
	}
	link := strings.TrimRight(base, "/") + "/reset-password?token=" + url.QueryEscape(token)
	body := "Reset your quikticket password:\n\n" + link +
		"\n\nThis link expires in one hour. If you did not ask for it, you can ignore this message.\n"
	if err := mailer.Send(user.Email, "Reset your quikticket password", body); err != nil {
		s.logger.Error("password reset mail", "err", err, "request_id", reqID)
	}
}

// ConfirmPasswordReset consumes a reset token and sets a new password.
func (s *Service) ConfirmPasswordReset(ctx context.Context, token, newPassword string) error {
	if s.cfg == nil || !s.cfg.Flags.PasswordReset {
		return ErrFeatureDisabled
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ErrResetToken
	}
	if len(newPassword) < 10 {
		return ErrPasswordTooShort
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	tokenHash := HashToken(token)
	var userID string
	err = db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		ident := repo.NewIdentity(q)
		uid, exp, used, err := ident.LockPasswordReset(ctx, tokenHash)
		if err != nil {
			if errors.Is(err, repo.ErrTokenRevoked) {
				return ErrResetToken
			}
			return err
		}
		if used != nil || !exp.After(s.clock.Now()) {
			return ErrResetToken
		}
		if err := ident.SetPasswordHash(ctx, uid, hash); err != nil {
			return err
		}
		if _, err := ident.RevokeOtherUserSessions(ctx, uid, ""); err != nil {
			return err
		}
		ok, err := ident.MarkPasswordResetUsed(ctx, tokenHash, s.clock.Now())
		if err != nil {
			return err
		}
		if !ok {
			return ErrResetToken
		}
		userID = uid
		return nil
	})
	if err != nil {
		return err
	}
	s.audit(ctx, "", userID, "", "password.reset.confirm", "ok", "password", "", "", "{}")
	return nil
}

// EnrollMFA stages a fresh TOTP secret and returns the otpauth URL an
// authenticator app can scan. Replacing a confirmed factor requires either
// the current password or a valid code from the active factor in proof.
// The active factor remains enabled until ConfirmMFA promotes the replacement.
func (s *Service) EnrollMFA(ctx context.Context, userID, email string, proof ...string) (secret, otpauthURL string, err error) {
	if s.cfg == nil || !s.cfg.Flags.MFA {
		return "", "", ErrFeatureDisabled
	}
	if err := requireSelf(ctx, userID); err != nil {
		return "", "", err
	}

	activeSecret, enabled, factorErr := s.ident().AuthFactor(ctx, userID)
	if factorErr != nil && !errors.Is(factorErr, repo.ErrNoAuthFactor) {
		return "", "", factorErr
	}
	if factorErr == nil && enabled {
		user, err := s.ident().UserByID(ctx, userID)
		if err != nil {
			return "", "", err
		}
		plain, err := s.openTOTP(activeSecret)
		if err != nil {
			return "", "", err
		}
		if !validMFAReplacementProof(user.PasswordHash, plain, proof, s.clock.Now()) {
			return "", "", ErrPasswordMismatch
		}
	}

	secret, err = newTOTPSecret()
	if err != nil {
		return "", "", err
	}
	stored, err := s.sealTOTP(secret)
	if err != nil {
		return "", "", err
	}
	if err := s.ident().UpsertAuthFactor(ctx, userID, stored); err != nil {
		return "", "", err
	}
	label := url.PathEscape("quikticket:" + email)
	otpauthURL = "otpauth://totp/" + label + "?secret=" + secret + "&issuer=quikticket&algorithm=SHA1&digits=6&period=30"
	return secret, otpauthURL, nil
}

func validMFAReplacementProof(passwordHash, activeSecret string, proof []string, now time.Time) bool {
	for _, candidate := range proof {
		if VerifyPassword(candidate, passwordHash) || totpMatch(activeSecret, candidate, now) {
			return true
		}
	}
	return false
}

// ConfirmMFA promotes the pending factor when its code matches.
func (s *Service) ConfirmMFA(ctx context.Context, userID, code string) error {
	if s.cfg == nil || !s.cfg.Flags.MFA {
		return ErrFeatureDisabled
	}
	if err := requireSelf(ctx, userID); err != nil {
		return err
	}
	secret, err := s.ident().PendingAuthFactor(ctx, userID)
	if err != nil {
		if errors.Is(err, repo.ErrNoAuthFactor) {
			return ErrMFACode
		}
		return err
	}
	plain, err := s.openTOTP(secret)
	if err != nil {
		return err
	}
	if !totpMatch(plain, code, s.clock.Now()) {
		return ErrMFACode
	}
	if err := s.ident().EnableAuthFactor(ctx, userID); err != nil {
		return err
	}
	s.totpSeen.reset(userID)
	s.audit(ctx, "", userID, "", "mfa.confirm", "ok", "totp", "", "", "{}")
	return nil
}

// SetAvatarURL records a path under /avatars/. The handler writes the bytes.
func (s *Service) SetAvatarURL(ctx context.Context, userID, avatarURL string) error {
	if s.cfg == nil || !s.cfg.Flags.Avatars {
		return ErrFeatureDisabled
	}
	if err := requireSelf(ctx, userID); err != nil {
		return err
	}
	if !strings.HasPrefix(avatarURL, "/avatars/") || strings.Contains(avatarURL, "..") {
		return fmt.Errorf("%w: avatar", ErrProfileField)
	}
	if err := s.ident().SetAvatarURL(ctx, userID, avatarURL); err != nil {
		return err
	}
	s.audit(ctx, "", userID, "", "avatar.update", "ok", "", "", "", "{}")
	return nil
}

// SessionForEmail opens a session for an existing user. OIDC uses it after the
// identity provider has asserted the email. It does not create accounts.
func (s *Service) SessionForEmail(ctx context.Context, email string) (LoginResult, error) {
	email = NormalizeEmail(email)
	var zero LoginResult
	if email == "" {
		return zero, ErrInvalidCredentials
	}
	user, err := s.ident().UserByEmail(ctx, email)
	if errors.Is(err, repo.ErrUserUnknown) {
		return zero, ErrInvalidCredentials
	}
	if err != nil {
		return zero, err
	}
	if !user.IsActive {
		return zero, ErrUserDisabled
	}
	member, err := s.resolveMembership(ctx, user.ID, "")
	if errors.Is(err, repo.ErrNoMembership) {
		n, nerr := s.ident().MembershipCount(ctx, user.ID)
		if nerr != nil {
			return zero, nerr
		}
		if n > 1 {
			return zero, ErrTenantRequired
		}
		return zero, ErrInvalidCredentials
	}
	if err != nil {
		return zero, err
	}
	if !member.IsActive {
		return zero, repo.ErrNoMembership
	}
	res, err := s.issueSession(ctx, s.ident(), user, member)
	if err != nil {
		return zero, err
	}
	s.enforceSessionCap(ctx, s.ident(), member.TenantID, user.ID)
	s.audit(ctx, member.TenantID, user.ID, email, "login", "ok", "oidc", "", "", "{}")
	return res, nil
}
