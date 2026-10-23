package authn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service issues and resolves credentials. Every request that needs an identity goes
// through here, so the REST API, MCP tools and CLI agree on who the caller is.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	clock  clock.Clock
	// touches throttles session/token activity writes (see shouldTouch).
	touches sync.Map
	// touchOps counts touch checks to schedule opportunistic pruning.
	touchOps int64
	// totpSeen blocks same-window TOTP replay at login.
	totpSeen totpReplayGuard
}

// NewService wires the identity service.
func NewService(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger.With("component", "authn"), clock: clock.Real{}}
}

// WithClock replaces the clock, used by tests that exercise session expiry.
func (s *Service) WithClock(c clock.Clock) *Service {
	s.clock = c
	return s
}

func (s *Service) ident() *repo.Identity { return repo.NewIdentity(s.pool) }

// LoginResult carries everything needed to complete a login in the browser.
type LoginResult struct {
	Actor        tenant.Actor
	SessionToken string
	CSRFToken    string
	ExpiresAt    time.Time
	SessionID    string
}

// Login verifies credentials and opens a server-side session.
//
// tenantSlug is optional: with a single membership the user does not need to name a
// tenant. Failure paths deliberately do the same amount of work and return the same
// error text so accounts cannot be enumerated.
func (s *Service) Login(ctx context.Context, email, password, tenantSlug, ip, userAgent, mfaCode string) (LoginResult, error) {
	email = NormalizeEmail(email)
	ident := s.ident()

	var zero LoginResult
	if email == "" || password == "" {
		s.audit(ctx, "", "", email, "login", "fail", "password", ip, userAgent, `{"reason":"empty"}`)
		return zero, ErrInvalidCredentials
	}

	user, err := ident.UserByEmail(ctx, email)
	if errors.Is(err, repo.ErrUserUnknown) {
		// Compare against a dummy hash so timing does not reveal account existence.
		_, _ = argonDummy(password)
		s.audit(ctx, "", "", email, "login", "fail", "password", ip, userAgent, `{"reason":"unknown_user"}`)
		return zero, ErrInvalidCredentials
	}
	if err != nil {
		return zero, err
	}

	member, err := s.resolveMembership(ctx, user.ID, tenantSlug)
	if err != nil {
		s.audit(ctx, "", user.ID, email, "login", "fail", "password", ip, userAgent, `{"reason":"no_membership"}`)
		return zero, ErrInvalidCredentials
	}

	locked, _, err := ident.IsLocked(ctx, member.TenantID, email)
	if err != nil {
		return zero, err
	}
	if locked {
		// The account stays locked, but the client sees the same response as an
		// unknown user. Verify anyway so this branch does not skip the slow hash.
		_ = VerifyPassword(password, user.PasswordHash)
		s.audit(ctx, member.TenantID, user.ID, email, "login", "locked", "password", ip, userAgent, "{}")
		return zero, ErrInvalidCredentials
	}

	if !VerifyPassword(password, user.PasswordHash) {
		lockedNow, err := ident.RegisterFailure(ctx, member.TenantID, email, s.cfg.LockoutMinutes())
		if err != nil {
			s.logger.Error("register failure", "err", err)
		}
		reason := "bad_password"
		if lockedNow {
			reason = "locked"
		}
		s.audit(ctx, member.TenantID, user.ID, email, "login", "fail", "password", ip, userAgent, `{"reason":"`+reason+`"}`)
		return zero, ErrInvalidCredentials
	}

	// Upgrade hashes written with weaker parameters.
	if NeedsRehash(user.PasswordHash) {
		if hash, err := HashPassword(password); err == nil {
			if err := ident.SetPasswordHash(ctx, user.ID, hash); err != nil {
				s.logger.Warn("rehash on login failed", "err", err, "user", user.ID)
			}
		}
	}

	if err := s.requireMFA(ctx, user.ID, mfaCode); err != nil {
		reason := "mfa_required"
		if errors.Is(err, ErrMFACode) {
			reason = "bad_mfa"
			// A wrong TOTP code counts toward lockout like a wrong password.
			if lockedNow, rerr := ident.RegisterFailure(ctx, member.TenantID, email, s.cfg.LockoutMinutes()); rerr != nil {
				s.logger.Error("register failure", "err", rerr)
			} else if lockedNow {
				reason = "locked"
			}
		}
		s.audit(ctx, member.TenantID, user.ID, email, "login", "fail", "totp", ip, userAgent, `{"reason":"`+reason+`"}`)
		return zero, err
	}

	// Only a fully verified login (password and, when enrolled, TOTP) resets the
	// lockout counter. Clearing earlier would let someone who knows the password
	// brute-force TOTP codes without ever accumulating failures.
	if err := ident.ClearFailures(ctx, member.TenantID, email); err != nil {
		s.logger.Warn("clear failures", "err", err)
	}

	sessionToken, err := NewToken(32)
	if err != nil {
		return zero, err
	}
	csrfToken, err := NewCSRFToken()
	if err != nil {
		return zero, err
	}
	expires := s.clock.Now().Add(s.cfg.SessionLifetime())
	sessionID, err := ident.CreateSession(ctx, member.TenantID, user.ID,
		s.hashSession(sessionToken), HashToken(csrfToken), ip, userAgent, expires)
	if err != nil {
		return zero, err
	}
	s.enforceSessionCap(ctx, ident, member.TenantID, user.ID)
	if err := ident.SetLastLogin(ctx, user.ID); err != nil {
		s.logger.Warn("set last login", "err", err)
	}
	s.audit(ctx, member.TenantID, user.ID, email, "login", "ok", "password", ip, userAgent, "{}")

	return LoginResult{
		Actor:        actorFromMembership(user, member, "session"),
		SessionToken: sessionToken,
		CSRFToken:    csrfToken,
		ExpiresAt:    expires,
		SessionID:    sessionID,
	}, nil
}

// requireMFA asks for a TOTP code only when the operator flag is on and this
// user has confirmed an authenticator. Flag off, or no factor, leaves password
// login alone.
func (s *Service) requireMFA(ctx context.Context, userID, code string) error {
	if s.cfg == nil || !s.cfg.Flags.MFA {
		return nil
	}
	secret, enabled, err := s.ident().AuthFactor(ctx, userID)
	if errors.Is(err, repo.ErrNoAuthFactor) {
		return nil
	}
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return ErrMFARequired
	}
	plain, err := s.openTOTP(secret)
	if err != nil {
		return err
	}
	step, ok := totpMatchStep(plain, code, s.clock.Now())
	if !ok {
		return ErrMFACode
	}
	// The in-memory guard is a same-process fast path. The database claim is
	// what stops another API replica from accepting the same timestep.
	if !s.totpSeen.claim(userID, step) {
		return ErrMFACode
	}
	claimed, err := s.ident().ClaimTOTPStep(ctx, userID, step)
	if err != nil {
		s.totpSeen.reset(userID)
		return err
	}
	if !claimed {
		return ErrMFACode
	}
	return nil
}

// resolveMembership picks the tenant the login applies to.
func (s *Service) resolveMembership(ctx context.Context, userID, tenantSlug string) (repo.Membership, error) {
	ident := s.ident()
	if tenantSlug != "" {
		t, err := ident.TenantBySlug(ctx, tenantSlug)
		if err != nil {
			return repo.Membership{}, err
		}
		return ident.Membership(ctx, t.ID, userID)
	}
	return ident.DefaultMembership(ctx, userID)
}

// ActorFromSession resolves a cookie session into an actor.
func (s *Service) ActorFromSession(ctx context.Context, token string) (tenant.Actor, string, error) {
	session, err := s.ident().SessionByToken(ctx, s.hashSession(token))
	if err != nil {
		return tenant.Actor{}, "", err
	}
	ident := s.ident()
	user, err := ident.UserByID(ctx, session.UserID)
	if err != nil {
		return tenant.Actor{}, "", err
	}
	if !user.IsActive {
		return tenant.Actor{}, "", ErrUserDisabled
	}
	member, err := ident.Membership(ctx, session.TenantID, session.UserID)
	if err != nil {
		return tenant.Actor{}, "", err
	}
	if !member.IsActive {
		return tenant.Actor{}, "", repo.ErrNoMembership
	}
	return actorFromMembership(user, member, "session"), session.ID, nil
}

// SessionCSRFHash returns the stored CSRF hash for a session token, for CSRF checks.
func (s *Service) SessionCSRFHash(ctx context.Context, token string) (string, error) {
	session, err := s.ident().SessionByToken(ctx, s.hashSession(token))
	if err != nil {
		return "", err
	}
	return session.CSRFHash, nil
}

func (s *Service) hashSession(token string) string {
	production := false
	secret := ""
	if s.cfg != nil {
		production = s.cfg.IsProduction()
		secret = s.cfg.SessionSecret
	}
	return HashSessionToken(production, secret, token)
}

// Logout revokes a session.
func (s *Service) Logout(ctx context.Context, sessionID, email string) error {
	if sessionID == "" {
		return nil
	}
	if err := s.ident().RevokeSession(ctx, sessionID); err != nil {
		return err
	}
	s.audit(ctx, "", "", email, "logout", "ok", "session", "", "", "{}")
	return nil
}

// ActorFromToken resolves a bearer API token into an actor. The returned token record
// tells the caller which scopes apply.
func (s *Service) ActorFromToken(ctx context.Context, plaintext string) (tenant.Actor, repo.TokenHit, error) {
	plaintext = strings.TrimPrefix(strings.TrimSpace(plaintext), "Bearer ")
	if plaintext == "" {
		return tenant.Actor{}, repo.TokenHit{}, ErrInvalidToken
	}
	hit, err := s.ident().APITokenByHash(ctx, HashToken(plaintext))
	if err != nil {
		return tenant.Actor{}, hit, err
	}
	if !hit.User.IsActive || !hit.Member.IsActive {
		return tenant.Actor{}, hit, ErrInvalidToken
	}
	actor := actorFromMembership(hit.User, hit.Member, "token")
	actor.TokenID = hit.Token.ID
	actor.Scopes = hit.Token.Scopes
	return actor, hit, nil
}

// TouchCredential updates last-seen bookkeeping at most once a minute per request flow.
// touchInterval bounds how often one credential's activity timestamp is
// rewritten. Every request would otherwise pay a hot-row UPDATE for a field
// that only feeds the session/token lists.
const touchInterval = time.Minute

// shouldTouch reports whether this credential is due for a write, and stamps
// the next due time when it is. The first touch after a process start always
// writes: ChangePassword's "keep this session" tie-break reads last_seen_at,
// so a fresh login must become the most recent session immediately, not one
// minute later.
func (s *Service) shouldTouch(key string, now time.Time) bool {
	if v, ok := s.touches.Load(key); ok {
		if last, isTime := v.(time.Time); isTime && now.Sub(last) < touchInterval {
			return false
		}
	}
	s.touches.Store(key, now)
	if atomic.AddInt64(&s.touchOps, 1)%1024 == 0 {
		s.touches.Range(func(k, v any) bool {
			if last, isTime := v.(time.Time); isTime && now.Sub(last) > 15*time.Minute {
				s.touches.Delete(k)
			}
			return true
		})
	}
	return true
}

func (s *Service) TouchCredential(ctx context.Context, sessionID, tokenID string) {
	ident := s.ident()
	now := s.clock.Now()
	if sessionID != "" {
		if key := "s:" + sessionID; s.shouldTouch(key, now) {
			if err := ident.TouchSession(ctx, sessionID); err != nil {
				s.touches.Delete(key)
				s.logger.Debug("touch session", "err", err)
			}
		}
	}
	if tokenID != "" {
		if key := "t:" + tokenID; s.shouldTouch(key, now) {
			if err := ident.TouchAPIToken(ctx, tokenID); err != nil {
				s.touches.Delete(key)
				s.logger.Debug("touch token", "err", err)
			}
		}
	}
}

// MintToken creates a long-lived API token. The plaintext is returned exactly once and
// only the hash is stored. The token belongs to the actor on ctx; a user id in the
// supplied actor that does not match is refused.
func (s *Service) MintToken(ctx context.Context, supplied tenant.Actor, name string, scopes []string, expires *time.Time) (plaintext string, tokenID string, err error) {
	actor, err := s.requireTokenActor(ctx, supplied)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(name) == "" {
		return "", "", errors.New("authn: token name is required")
	}
	if scopes == nil {
		scopes = []string{} // nil would reach the driver as SQL NULL, not an empty array
	}
	secret, err := NewToken(30)
	if err != nil {
		return "", "", err
	}
	id8 := secret
	if len(id8) > 8 {
		id8 = id8[:8]
	}
	plaintext = TokenPrefix + id8 + "_" + secret
	prefix := TokenPrefix + id8 + "_"

	tokenID, err = s.ident().CreateAPIToken(ctx, actor.TenantID, actor.UserID, name, HashToken(plaintext), prefix, scopes, expires)
	if err != nil {
		if repoErr := db.IsUnique(err); repoErr {
			return "", "", fmt.Errorf("a token named %q already exists", name)
		}
		return "", "", err
	}
	s.audit(ctx, actor.TenantID, actor.UserID, actor.Email, "token.create", "ok", actor.Via, "", "",
		fmt.Sprintf(`{"name":%q,"scopes":%d}`, name, len(scopes)))
	return plaintext, tokenID, nil
}

// ListTokens returns the caller's tenant tokens. The tenant id comes from ctx.
func (s *Service) ListTokens(ctx context.Context) ([]repo.APIToken, error) {
	actor, err := s.requireTokenActor(ctx, tenant.Actor{})
	if err != nil {
		return nil, err
	}
	return s.ident().ListAPITokens(ctx, actor.TenantID)
}

// RevokeToken removes an API token owned by the actor on ctx.
func (s *Service) RevokeToken(ctx context.Context, supplied tenant.Actor, tokenID string) error {
	actor, err := s.requireTokenActor(ctx, supplied)
	if err != nil {
		return err
	}
	if err := s.ident().RevokeAPIToken(ctx, actor.TenantID, tokenID); err != nil {
		return err
	}
	s.audit(ctx, actor.TenantID, actor.UserID, actor.Email, "token.revoke", "ok", actor.Via, "", "",
		fmt.Sprintf(`{"token_id":%q}`, tokenID))
	return nil
}

// CanGrantRole reports whether inviter may invite targetRole. Every built-in
// permission of the target must be covered by the inviter's effective grant
// (scopes narrow it; "*" covers any known role, which is why an admin may
// invite anyone and a manager may not invite an admin). An unknown role,
// whose default set is empty, is refused.
func CanGrantRole(inviter authz.Grant, targetRole string) bool {
	want := authz.DefaultPermissions(targetRole)
	if len(want) == 0 {
		return false
	}
	held := authz.Grant{Permissions: inviter.Effective()}
	for _, perm := range want {
		if !held.Allows(perm) {
			return false
		}
	}
	return true
}

// AcceptInvite completes an invitation.
//
// A brand-new email sets the password, joins the tenant and opens a session.
// An email that already has a real password never has that hash changed and
// never has an existing membership's role changed. Joining that account is
// allowed only when sessionEmail is that same user; otherwise the token stays
// pending. A row whose hash cannot verify (inbound mail stores "!") has no
// credential yet, so the invite sets the first password without a session —
// the same moment a brand-new account gets one. That is what lets the CLI
// invite for a mail-only admin email actually be accepted.
func (s *Service) AcceptInvite(ctx context.Context, token, password, sessionEmail string) (LoginResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return LoginResult{}, repo.ErrTokenRevoked
	}
	tokenHash := HashToken(token)
	sessionEmail = NormalizeEmail(sessionEmail)

	ident := s.ident()
	tenantID, email, _, err := ident.LookupInvite(ctx, tokenHash)
	if err != nil {
		return LoginResult{}, err
	}
	email = NormalizeEmail(email)

	existing, err := ident.UserByEmail(ctx, email)
	switch {
	case errors.Is(err, repo.ErrUserUnknown):
		if len(password) < 10 {
			return LoginResult{}, errPasswordTooShort
		}
		return s.acceptNewUser(ctx, tokenHash, email, password)
	case err != nil:
		return LoginResult{}, err
	default:
		if passwordUnset(existing.PasswordHash) {
			return s.acceptPasswordlessUser(ctx, tokenHash, email, password, existing)
		}
		return s.acceptExistingUser(ctx, tokenHash, tenantID, email, existing, sessionEmail)
	}
}

// passwordUnset reports a stored hash that cannot verify. PHC hashes start
// with '$'. The mail gateway's "!" sentinel does not.
func passwordUnset(stored string) bool {
	return !strings.HasPrefix(stored, "$")
}

// acceptNewUser sets the first password. The invite is consumed only after
// the user and membership exist.
func (s *Service) acceptNewUser(ctx context.Context, tokenHash, email, password string) (LoginResult, error) {
	hash, err := HashPassword(password)
	if err != nil {
		return LoginResult{}, err
	}
	var res LoginResult
	err = db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		txIdent := repo.NewIdentity(q)
		tenantID, _, role, err := txIdent.LockInvite(ctx, tokenHash)
		if err != nil {
			return err
		}
		// Lost a race with another accept or with inbound mail.
		if u, uerr := txIdent.UserByEmail(ctx, email); uerr == nil {
			if !passwordUnset(u.PasswordHash) {
				return ErrInviteSigninRequired
			}
			return s.finishPasswordless(ctx, txIdent, tokenHash, tenantID, role, u, hash, &res)
		} else if !errors.Is(uerr, repo.ErrUserUnknown) {
			return uerr
		}
		userID, err := txIdent.CreateUser(ctx, email, hash, displayNameFromEmail(email))
		if db.IsUnique(err) {
			u, uerr := txIdent.UserByEmail(ctx, email)
			if uerr == nil && passwordUnset(u.PasswordHash) {
				return s.finishPasswordless(ctx, txIdent, tokenHash, tenantID, role, u, hash, &res)
			}
			return ErrInviteSigninRequired
		}
		if err != nil {
			return err
		}
		existed, err := txIdent.AddMembership(ctx, tenantID, userID, role)
		if err != nil {
			return err
		}
		if existed {
			return ErrAlreadyMember
		}
		return s.consumeAndOpen(ctx, txIdent, tokenHash, tenantID, userID, &res)
	})
	if err != nil {
		return LoginResult{}, wrapAcceptErr(err)
	}
	s.enforceSessionCap(ctx, s.ident(), res.Actor.TenantID, res.Actor.UserID)
	s.audit(ctx, res.Actor.TenantID, res.Actor.UserID, email, "invite.accept", "ok", "invite", "", "", "{}")
	return res, nil
}

// acceptPasswordlessUser sets the first password on an account that cannot
// sign in yet. An existing membership keeps its role. A real PHC hash is
// never written: SetPasswordIfUnset refuses it, and the caller falls through
// to the sign-in path.
func (s *Service) acceptPasswordlessUser(ctx context.Context, tokenHash, email, password string, user repo.User) (LoginResult, error) {
	if len(password) < 10 {
		return LoginResult{}, errPasswordTooShort
	}
	hash, err := HashPassword(password)
	if err != nil {
		return LoginResult{}, err
	}
	var res LoginResult
	err = db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		txIdent := repo.NewIdentity(q)
		tenantID, em, role, err := txIdent.LockInvite(ctx, tokenHash)
		if err != nil {
			return err
		}
		if NormalizeEmail(em) != email {
			return repo.ErrTokenRevoked
		}
		return s.finishPasswordless(ctx, txIdent, tokenHash, tenantID, role, user, hash, &res)
	})
	if err != nil {
		return LoginResult{}, wrapAcceptErr(err)
	}
	s.enforceSessionCap(ctx, s.ident(), res.Actor.TenantID, res.Actor.UserID)
	s.audit(ctx, res.Actor.TenantID, res.Actor.UserID, email, "invite.accept", "ok", "invite", "", "", "{}")
	return res, nil
}

// finishPasswordless sets the first password, adds a membership without
// touching an existing role, and consumes the invite. The invite row must
// already be locked in this transaction.
func (s *Service) finishPasswordless(ctx context.Context, ident *repo.Identity, tokenHash, tenantID, role string, user repo.User, hash string, res *LoginResult) error {
	updated, err := ident.SetPasswordIfUnset(ctx, user.ID, hash)
	if err != nil {
		return err
	}
	if !updated {
		return ErrInviteSigninRequired
	}
	if _, err := ident.AddMembership(ctx, tenantID, user.ID, role); err != nil {
		return err
	}
	return s.consumeAndOpen(ctx, ident, tokenHash, tenantID, user.ID, res)
}

// acceptExistingUser joins the tenant only for the invited account. Password
// hashes and existing roles are never written.
func (s *Service) acceptExistingUser(ctx context.Context, tokenHash, tenantID, email string, user repo.User, sessionEmail string) (LoginResult, error) {
	if sessionEmail == "" {
		return LoginResult{}, ErrInviteSigninRequired
	}
	if sessionEmail != email {
		return LoginResult{}, ErrInviteWrongUser
	}
	if _, err := s.ident().Membership(ctx, tenantID, user.ID); err == nil {
		return LoginResult{}, ErrAlreadyMember
	} else if !errors.Is(err, repo.ErrNoMembership) {
		return LoginResult{}, err
	}

	var res LoginResult
	err := db.RunInTx(ctx, s.pool, func(q db.Querier) error {
		txIdent := repo.NewIdentity(q)
		tid, em, rl, err := txIdent.LockInvite(ctx, tokenHash)
		if err != nil {
			return err
		}
		if NormalizeEmail(em) != email {
			return repo.ErrTokenRevoked
		}
		if _, merr := txIdent.Membership(ctx, tid, user.ID); merr == nil {
			return ErrAlreadyMember
		} else if !errors.Is(merr, repo.ErrNoMembership) {
			return merr
		}
		existed, err := txIdent.AddMembership(ctx, tid, user.ID, rl)
		if err != nil {
			return err
		}
		if existed {
			return ErrAlreadyMember
		}
		return s.consumeAndOpen(ctx, txIdent, tokenHash, tid, user.ID, &res)
	})
	if err != nil {
		return LoginResult{}, wrapAcceptErr(err)
	}
	s.enforceSessionCap(ctx, s.ident(), res.Actor.TenantID, res.Actor.UserID)
	s.audit(ctx, res.Actor.TenantID, res.Actor.UserID, email, "invite.accept", "ok", "invite", "", "", "{}")
	return res, nil
}

// consumeAndOpen marks the invite accepted and opens a session on the same
// transaction. A later failure rolls the consumption back.
func (s *Service) consumeAndOpen(ctx context.Context, ident *repo.Identity, tokenHash, tenantID, userID string, res *LoginResult) error {
	ok, err := ident.MarkInviteAccepted(ctx, tokenHash)
	if err != nil {
		return err
	}
	if !ok {
		return repo.ErrTokenRevoked
	}
	user, err := ident.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	member, err := ident.Membership(ctx, tenantID, userID)
	if err != nil {
		return err
	}
	opened, err := s.issueSession(ctx, ident, user, member)
	if err != nil {
		return err
	}
	*res = opened
	return nil
}

func (s *Service) issueSession(ctx context.Context, ident *repo.Identity, user repo.User, member repo.Membership) (LoginResult, error) {
	sessionToken, err := NewToken(32)
	if err != nil {
		return LoginResult{}, err
	}
	csrfToken, err := NewCSRFToken()
	if err != nil {
		return LoginResult{}, err
	}
	expires := s.clock.Now().Add(s.cfg.SessionLifetime())
	sessionID, err := ident.CreateSession(ctx, member.TenantID, user.ID,
		s.hashSession(sessionToken), HashToken(csrfToken), "", "", expires)
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{
		Actor:        actorFromMembership(user, member, "session"),
		SessionToken: sessionToken,
		CSRFToken:    csrfToken,
		ExpiresAt:    expires,
		SessionID:    sessionID,
	}, nil
}

func wrapAcceptErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, repo.ErrTokenRevoked) ||
		errors.Is(err, ErrInviteSigninRequired) ||
		errors.Is(err, ErrInviteWrongUser) ||
		errors.Is(err, ErrAlreadyMember) ||
		errors.Is(err, errPasswordTooShort) {
		return err
	}
	return fmt.Errorf("authn: accept invite: %w", err)
}

// displayNameFromEmail turns "ada.lovelace@example.com" into "Ada.Lovelace" so an
// invited user is not anonymous in the UI before they edit their profile.
func displayNameFromEmail(email string) string {
	local := email
	if i := strings.IndexByte(email, '@'); i > 0 {
		local = email[:i]
	}
	runes := []rune(local)
	for i := range runes {
		if i == 0 || runes[i-1] == '.' || runes[i-1] == '_' || runes[i-1] == '-' {
			runes[i] = []rune(strings.ToUpper(string(runes[i])))[0]
		}
	}
	name := strings.TrimSpace(string(runes))
	if name == "" {
		return email
	}
	return name
}

func actorFromMembership(user repo.User, member repo.Membership, via string) tenant.Actor {
	return tenant.Actor{
		UserID:   user.ID,
		Email:    user.Email,
		Name:     user.DisplayName,
		TenantID: member.TenantID,
		Tenant:   member.TenantSlug,
		Role:     member.Role,
		Via:      via,
	}
}

// requireTokenActor demands token:manage and refuses a supplied identity that
// is not the actor already on ctx.
func (s *Service) requireTokenActor(ctx context.Context, supplied tenant.Actor) (tenant.Actor, error) {
	if err := authz.Require(ctx, authz.TokenManage); err != nil {
		return tenant.Actor{}, err
	}
	actor, ok := tenant.FromContext(ctx)
	if !ok || actor.UserID == "" || actor.TenantID == "" {
		return tenant.Actor{}, authz.ErrNoActor
	}
	if supplied.UserID != "" && supplied.UserID != actor.UserID {
		return tenant.Actor{}, authz.ErrDenied{Permission: "self"}
	}
	if supplied.TenantID != "" && supplied.TenantID != actor.TenantID {
		return tenant.Actor{}, authz.ErrDenied{Permission: "self"}
	}
	return actor, nil
}

func (s *Service) audit(ctx context.Context, tenantID, userID, email, action, outcome, via, ip, ua, detail string) {
	if err := s.ident().RecordAuthAudit(ctx, tenantID, userID, email, action, outcome, via, ip, ua, []byte(detail)); err != nil {
		s.logger.Warn("auth audit failed", "err", err, "action", action)
	}
}

// ErrInvalidToken is returned for unknown, revoked or expired bearer tokens.
var ErrInvalidToken = errors.New("invalid api token")

// ErrUserDisabled is returned when the account is deactivated.
var ErrUserDisabled = errors.New("user account is disabled")

// ErrInviteSigninRequired is returned when the invited email already has an
// account and the accept request is anonymous. The token is not consumed.
var ErrInviteSigninRequired = errors.New("sign in as the invited user before accepting this invite")

// ErrInviteWrongUser is returned when the signed-in account is not the invited
// email. The token is not consumed.
var ErrInviteWrongUser = errors.New("this invite belongs to a different account")

// ErrAlreadyMember is returned when the invited account is already a member of
// the tenant. Role and password are left unchanged and the token is not consumed.
var ErrAlreadyMember = errors.New("already a member of this tenant")

var errPasswordTooShort = errors.New("password must be at least 10 characters")

func argonDummy(password string) (string, error) {
	return HashPassword("dummy:" + password)
}

// enforceSessionCap revokes the user's oldest sessions beyond the configured
// concurrent limit. A failure is logged but never blocks a good login: the
// cap is hygiene (stale tokens on shared machines), not integrity.
func (s *Service) enforceSessionCap(ctx context.Context, ident *repo.Identity, tenantID, userID string) {
	if s.cfg.Auth.MaxSessions <= 0 {
		return
	}
	n, err := ident.EvictOldSessions(ctx, tenantID, userID, s.cfg.Auth.MaxSessions)
	if err != nil {
		s.logger.Warn("session cap eviction failed", "err", err)
		return
	}
	if n > 0 {
		s.audit(ctx, tenantID, userID, "", "session.evict", "ok", "max_sessions", "", "", fmt.Sprintf(`{"evicted":%d}`, n))
	}
}
