package repo

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Identity errors map onto HTTP status codes in the auth layer.
var (
	ErrUserUnknown    = errors.New("identity: unknown user")
	ErrUserDisabled   = errors.New("identity: user disabled")
	ErrNoMembership   = errors.New("identity: user is not a member of this tenant")
	ErrSessionExpired = errors.New("identity: session expired")
	ErrTokenRevoked   = errors.New("identity: token revoked or expired")
	ErrLocked         = errors.New("identity: too many failed attempts")
	ErrNoAuthFactor   = errors.New("identity: no authenticator")
)

const stagedAuthFactorPrefix = "v1:"

// User is the global identity record.
type User struct {
	ID               string
	Email            string
	PasswordHash     string
	DisplayName      string
	Title            string
	Phone            string
	Locale           string
	Timezone         string
	AvatarURL        string
	IsActive         bool
	IsServiceAccount bool
	LastLoginAt      *time.Time
}

// Membership ties a user to a tenant with a role name.
type Membership struct {
	TenantID   string
	TenantSlug string
	TenantName string
	UserID     string
	Role       string
	IsActive   bool
}

// TenantRow is a minimal tenant view used during authentication.
type TenantRow struct {
	ID       string
	Slug     string
	Name     string
	Timezone string
}

// Identity is the SQL for the authentication and session tables.
type Identity struct{ Q db.Querier }

// NewIdentity builds an Identity repository on the given querier (pool or tx).
func NewIdentity(q db.Querier) *Identity { return &Identity{Q: q} }

// UserByEmail loads a user by email (case-insensitive via citext).
func (r *Identity) UserByEmail(ctx context.Context, email string) (User, error) {
	var u User
	err := r.Q.QueryRow(ctx, `
		SELECT id, email, password_hash, display_name, title, phone, locale, timezone,
		       avatar_url, is_active, is_service_account, last_login_at
		FROM users WHERE email = $1`, email).Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Title, &u.Phone, &u.Locale,
		&u.Timezone, &u.AvatarURL, &u.IsActive, &u.IsServiceAccount, &u.LastLoginAt)
	if db.IsNotFound(err) {
		return u, ErrUserUnknown
	}
	return u, err
}

// UserByID loads a user by primary key.
func (r *Identity) UserByID(ctx context.Context, id string) (User, error) {
	var u User
	err := r.Q.QueryRow(ctx, `
		SELECT id, email, password_hash, display_name, title, phone, locale, timezone,
		       avatar_url, is_active, is_service_account, last_login_at
		FROM users WHERE id = $1`, id).Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Title, &u.Phone, &u.Locale,
		&u.Timezone, &u.AvatarURL, &u.IsActive, &u.IsServiceAccount, &u.LastLoginAt)
	if db.IsNotFound(err) {
		return u, ErrUserUnknown
	}
	return u, err
}

// TenantBySlug resolves a tenant from its URL slug.
func (r *Identity) TenantBySlug(ctx context.Context, slug string) (TenantRow, error) {
	var t TenantRow
	err := r.Q.QueryRow(ctx, `
		SELECT id, slug, name, timezone FROM tenants WHERE slug = $1`, slug).
		Scan(&t.ID, &t.Slug, &t.Name, &t.Timezone)
	if db.IsNotFound(err) {
		return t, ErrNoMembership
	}
	return t, err
}

// Membership loads the tenant/user pairing with its role.
func (r *Identity) Membership(ctx context.Context, tenantID, userID string) (Membership, error) {
	var m Membership
	err := r.Q.QueryRow(ctx, `
		SELECT m.tenant_id, t.slug, t.name, m.user_id, m.role, m.is_active
		FROM memberships m JOIN tenants t ON t.id = m.tenant_id
		WHERE m.tenant_id = $1 AND m.user_id = $2`, tenantID, userID).
		Scan(&m.TenantID, &m.TenantSlug, &m.TenantName, &m.UserID, &m.Role, &m.IsActive)
	if db.IsNotFound(err) {
		return m, ErrNoMembership
	}
	return m, err
}

// DefaultMembership returns the only membership when a user has exactly one, so single
// tenant installs never need to name their tenant at login.
func (r *Identity) DefaultMembership(ctx context.Context, userID string) (Membership, error) {
	var m Membership
	err := r.Q.QueryRow(ctx, `
		SELECT m.tenant_id, t.slug, t.name, m.user_id, m.role, m.is_active
		FROM memberships m JOIN tenants t ON t.id = m.tenant_id
		WHERE m.user_id = $1 AND m.is_active
		ORDER BY t.slug
		LIMIT 2 OFFSET 0`, userID).
		Scan(&m.TenantID, &m.TenantSlug, &m.TenantName, &m.UserID, &m.Role, &m.IsActive)
	if db.IsNotFound(err) {
		return m, ErrNoMembership
	}
	if err != nil {
		return m, err
	}
	// More than one membership means the caller must pick one explicitly.
	var count int
	if err := r.Q.QueryRow(ctx,
		`SELECT count(*) FROM memberships WHERE user_id = $1 AND is_active`, userID).Scan(&count); err != nil {
		return m, err
	}
	if count != 1 {
		return m, ErrNoMembership
	}
	return m, nil
}

// MembershipCount counts a user's active tenants, used to tell "no access" from
// "you belong to several tenants".
func (r *Identity) MembershipCount(ctx context.Context, userID string) (int, error) {
	var n int
	err := r.Q.QueryRow(ctx,
		`SELECT count(*) FROM memberships WHERE user_id = $1 AND is_active`, userID).Scan(&n)
	return n, err
}

// RolePermissions returns the custom permission list for a role name, or nil when the
// role uses the built-in defaults.
func (r *Identity) RolePermissions(ctx context.Context, tenantID, roleName string) ([]string, error) {
	var perms []string
	err := r.Q.QueryRow(ctx, `SELECT permissions FROM roles WHERE tenant_id = $1 AND name = $2`,
		tenantID, roleName).Scan(&perms)
	if db.IsNotFound(err) {
		return nil, nil
	}
	return perms, err
}

// RoleRow is one tenant role with its custom permission override.
type RoleRow struct {
	Name        string
	Description string
	Builtin     bool
	Permissions []string
}

// ListRoles returns the tenant's roles, built-ins first.
func (r *Identity) ListRoles(ctx context.Context, tenantID string) ([]RoleRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT name, description, is_builtin, permissions
		FROM roles WHERE tenant_id = $1 ORDER BY is_builtin DESC, name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RoleRow
	for rows.Next() {
		var rr RoleRow
		if err := rows.Scan(&rr.Name, &rr.Description, &rr.Builtin, &rr.Permissions); err != nil {
			return nil, err
		}
		out = append(out, rr)
	}
	return out, rows.Err()
}

// AvatarOwnedByTenant reports whether an active member of the tenant already
// uses avatarURL, which is how uploaded avatar files are authorised for reads.
func (r *Identity) AvatarOwnedByTenant(ctx context.Context, tenantID, avatarURL string) (bool, error) {
	var exists bool
	err := r.Q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM users u
			JOIN memberships m ON m.user_id = u.id
			WHERE m.tenant_id::text = $1 AND m.is_active AND u.avatar_url = $2
		)`, tenantID, avatarURL).Scan(&exists)
	return exists, err
}

// SetLastLogin stamps the successful login time.
func (r *Identity) SetLastLogin(ctx context.Context, userID string) error {
	_, err := r.Q.Exec(ctx, `UPDATE users SET last_login_at = clock_timestamp() WHERE id = $1`, userID)
	return err
}

// SessionInfo is a live session row without any token hash, for the
// caller's own session list.
type SessionInfo struct {
	ID         string
	TenantID   string
	UserAgent  string
	IP         string
	ExpiresAt  time.Time
	LastSeenAt time.Time
	CreatedAt  time.Time
}

// Session is a server-side cookie session.
type Session struct {
	ID         string
	TenantID   string
	UserID     string
	TokenHash  string
	CSRFHash   string
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

// CreateSession stores a new session; tokenHash/csrfHash are already hashed.
func (r *Identity) CreateSession(ctx context.Context, tenantID, userID, tokenHash, csrfHash, ip, userAgent string, expiresAt time.Time) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO sessions (tenant_id, user_id, token_hash, csrf_hash, ip, user_agent, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id`, tenantID, userID, tokenHash, csrfHash, ip, userAgent, expiresAt).Scan(&id)
	return id, err
}

// EvictOldSessions revokes all but the newest `keep` live sessions for one
// user (keep <= 0 means unlimited). The newest session is the caller's own,
// just created, so a fresh login never cuts itself.
func (r *Identity) EvictOldSessions(ctx context.Context, tenantID, userID string, keep int) (int64, error) {
	if keep <= 0 {
		return 0, nil
	}
	tag, err := r.Q.Exec(ctx, `
		UPDATE sessions SET revoked_at = clock_timestamp()
		WHERE tenant_id = $1 AND user_id = $2 AND revoked_at IS NULL
		  AND id NOT IN (
			SELECT id FROM sessions
			WHERE tenant_id = $1 AND user_id = $2 AND revoked_at IS NULL
			ORDER BY created_at DESC, id DESC
			LIMIT $3)`, tenantID, userID, keep)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// SessionByToken resolves a session from its token hash.
func (r *Identity) SessionByToken(ctx context.Context, tokenHash string) (Session, error) {
	var s Session
	err := r.Q.QueryRow(ctx, `
		SELECT id, tenant_id, user_id, token_hash, csrf_hash, expires_at, last_seen_at
		FROM sessions
		WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash).
		Scan(&s.ID, &s.TenantID, &s.UserID, &s.TokenHash, &s.CSRFHash, &s.ExpiresAt, &s.LastSeenAt)
	if db.IsNotFound(err) {
		return s, ErrSessionExpired
	}
	if err != nil {
		return s, err
	}
	if s.ExpiresAt.Before(time.Now().UTC()) {
		return s, ErrSessionExpired
	}
	return s, nil
}

// TouchSession updates the last-seen time, throttled by the caller.
func (r *Identity) TouchSession(ctx context.Context, id string) error {
	_, err := r.Q.Exec(ctx, `UPDATE sessions SET last_seen_at = clock_timestamp() WHERE id = $1`, id)
	return err
}

// RevokeSession ends a session (logout).
func (r *Identity) RevokeSession(ctx context.Context, id string) error {
	_, err := r.Q.Exec(ctx,
		`UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1 AND revoked_at IS NULL`, id)
	return err
}

// RevokeUserSessions signs the user out everywhere in a tenant.
func (r *Identity) RevokeUserSessions(ctx context.Context, tenantID, userID string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sessions SET revoked_at = clock_timestamp()
		WHERE tenant_id = $1 AND user_id = $2 AND revoked_at IS NULL`, tenantID, userID)
	return err
}

// PurgeExpiredSessions deletes stale rows; returns how many were removed.
func (r *Identity) PurgeExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := r.Q.Exec(ctx, `DELETE FROM sessions WHERE expires_at < clock_timestamp() - interval '7 days'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// APIToken is a bearer credential for REST and MCP.
type APIToken struct {
	ID         string
	TenantID   string
	UserID     string
	Name       string
	Prefix     string
	Scopes     []string
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
	CreatedAt  time.Time
}

// CreateAPIToken stores a hashed bearer token and returns its id.
func (r *Identity) CreateAPIToken(ctx context.Context, tenantID, userID, name, tokenHash, prefix string, scopes []string, expiresAt *time.Time) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO api_tokens (tenant_id, user_id, name, token_hash, token_prefix, scopes, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id`, tenantID, userID, name, tokenHash, prefix, scopes, expiresAt).Scan(&id)
	return id, err
}

// TokenHit is the resolved bearer token plus the identity behind it.
type TokenHit struct {
	Token  APIToken
	User   User
	Member Membership
}

// APITokenByHash resolves a bearer token and its holder's membership in one query so
// the hot path stays a single round trip.
func (r *Identity) APITokenByHash(ctx context.Context, tokenHash string) (TokenHit, error) {
	var h TokenHit
	var expiresAt, lastUsed *time.Time
	err := r.Q.QueryRow(ctx, `
		SELECT t.id, t.tenant_id, t.user_id, t.name, t.token_prefix, t.scopes,
		       t.last_used_at, t.expires_at,
		       u.id, u.email, u.password_hash, u.display_name, u.title, u.phone, u.locale,
		       u.timezone, u.avatar_url, u.is_active, u.is_service_account, u.last_login_at,
		       m.role, m.is_active, ten.slug, ten.name
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
		JOIN memberships m ON m.tenant_id = t.tenant_id AND m.user_id = t.user_id
		JOIN tenants ten ON ten.id = t.tenant_id
		WHERE t.token_hash = $1 AND t.revoked_at IS NULL`, tokenHash).
		Scan(&h.Token.ID, &h.Token.TenantID, &h.Token.UserID, &h.Token.Name, &h.Token.Prefix,
			&h.Token.Scopes, &lastUsed, &expiresAt,
			&h.User.ID, &h.User.Email, &h.User.PasswordHash, &h.User.DisplayName, &h.User.Title, &h.User.Phone,
			&h.User.Locale, &h.User.Timezone, &h.User.AvatarURL, &h.User.IsActive, &h.User.IsServiceAccount, &h.User.LastLoginAt,
			&h.Member.Role, &h.Member.IsActive, &h.Member.TenantSlug, &h.Member.TenantName)
	if db.IsNotFound(err) {
		return h, ErrTokenRevoked
	}
	if err != nil {
		return h, err
	}
	// The join guarantees token and membership share the tenant; the actor builder
	// reads the tenant from the membership, so an unfilled Member.TenantID silently
	// turns every tenant-scoped query into `tenant_id = ''`.
	h.Member.TenantID = h.Token.TenantID
	h.Token.LastUsedAt = lastUsed
	h.Token.ExpiresAt = expiresAt
	if expiresAt != nil && expiresAt.Before(time.Now().UTC()) {
		return h, ErrTokenRevoked
	}
	return h, nil
}

// TouchAPIToken records token use (throttled by the caller).
func (r *Identity) TouchAPIToken(ctx context.Context, id string) error {
	_, err := r.Q.Exec(ctx, `UPDATE api_tokens SET last_used_at = clock_timestamp() WHERE id = $1`, id)
	return err
}

// ListAPITokens returns tokens for a tenant without exposing any hash material.
func (r *Identity) ListAPITokens(ctx context.Context, tenantID string) ([]APIToken, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.tenant_id, t.user_id, t.name, t.token_prefix, t.scopes,
		       t.last_used_at, t.expires_at, t.created_at
		FROM api_tokens t
		WHERE t.tenant_id = $1 AND t.revoked_at IS NULL
		ORDER BY t.created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.TenantID, &t.UserID, &t.Name, &t.Prefix, &t.Scopes,
			&t.LastUsedAt, &t.ExpiresAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAPIToken revokes a token within a tenant.
func (r *Identity) RevokeAPIToken(ctx context.Context, tenantID, tokenID string) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = clock_timestamp()
		WHERE tenant_id = $1 AND id::text = $2 AND revoked_at IS NULL`, tenantID, tokenID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTokenRevoked
	}
	return nil
}

// RecordAuthAudit appends an authentication event. Failures here must not break login.
func (r *Identity) RecordAuthAudit(ctx context.Context, tenantID, userID, email, action, outcome, via, ip, userAgent string, detail []byte) error {
	if detail == nil {
		detail = []byte(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO auth_audit (tenant_id, user_id, email, action, outcome, via, ip, user_agent, detail)
		VALUES ($1, NULLIF($2,'')::uuid, $3, $4, $5, $6, $7, $8, COALESCE($9::jsonb, '{}'::jsonb))`,
		nullable(tenantID), userID, email, action, outcome, via, ip, userAgent, string(detail))
	return err
}

// MaxFailedLogins is the number of consecutive failures that locks an identity.
const MaxFailedLogins = 5

// RegisterFailure counts a failed login and returns whether the identity is now locked.
// Minutes are passed as an integer so Postgres parses the interval unambiguously.
func (r *Identity) RegisterFailure(ctx context.Context, tenantID string, email string, lockMinutes int) (locked bool, err error) {
	_, err = r.Q.Exec(ctx, `
		INSERT INTO auth_attempts (tenant_id, email, failures)
		VALUES ($1, $2, 1)
		ON CONFLICT (tenant_id, email)
		DO UPDATE SET failures = auth_attempts.failures + 1, updated_at = clock_timestamp()`,
		tenantID, email)
	if err != nil {
		return false, err
	}

	if lockMinutes <= 0 {
		lockMinutes = 15
	}
	if _, err := r.Q.Exec(ctx, `
		UPDATE auth_attempts
		SET locked_until = clock_timestamp() + make_interval(mins => $3::int), updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND email = $2 AND failures >= $4`,
		tenantID, email, lockMinutes, MaxFailedLogins); err != nil {
		return false, err
	}

	var until *time.Time
	err = r.Q.QueryRow(ctx, `SELECT locked_until FROM auth_attempts WHERE tenant_id = $1 AND email = $2`,
		tenantID, email).Scan(&until)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	return until != nil && until.After(time.Now().UTC()), nil
}

// ClearFailures resets the failed-login counter after a successful login.
func (r *Identity) ClearFailures(ctx context.Context, tenantID string, email string) error {
	_, err := r.Q.Exec(ctx, `
		DELETE FROM auth_attempts WHERE tenant_id = $1 AND email = $2`, tenantID, email)
	return err
}

// IsLocked reports whether an identity is currently locked out.
func (r *Identity) IsLocked(ctx context.Context, tenantID string, email string) (bool, *time.Time, error) {
	var until *time.Time
	err := r.Q.QueryRow(ctx, `SELECT locked_until FROM auth_attempts WHERE tenant_id = $1 AND email = $2`,
		tenantID, email).Scan(&until)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if until == nil {
		return false, nil, nil
	}
	return until.After(time.Now().UTC()), until, nil
}

// UserIDByEmailInTenant resolves an email to a member of this specific
// tenant; no match surfaces the driver's no-rows error for the caller to
// translate.
func (r *Identity) UserIDByEmailInTenant(ctx context.Context, tenantID, email string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT u.id::text
		FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND lower(u.email::text) = lower($2)`, tenantID, email).Scan(&id)
	return id, err
}

// InviteStatus answers what bulk import should do with an address:
// "member" (already joined this tenant), "pending" (an unexpired invite
// exists), or "none". One roundtrip per row, no races to worry about —
// import re-checking itself would be racy anyway, and duplicates here are
// cosmetic, not harmful.
func (r *Identity) InviteStatus(ctx context.Context, tenantID, email string) (string, error) {
	var state string
	err := r.Q.QueryRow(ctx, `
		SELECT CASE
			WHEN EXISTS (
				SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
				WHERE m.tenant_id = $1 AND lower(u.email::text) = lower($2))
			THEN 'member'
			WHEN EXISTS (
				SELECT 1 FROM invites
				WHERE tenant_id = $1 AND lower(email::text) = lower($2)
				  AND accepted_at IS NULL AND expires_at > clock_timestamp())
			THEN 'pending'
			ELSE 'none'
		END`, tenantID, email).Scan(&state)
	return state, err
}

// SupersedePendingInvites expires still-open invitations for one tenant and
// address so a replacement link is the only one that can be accepted.
func (r *Identity) SupersedePendingInvites(ctx context.Context, tenantID, email string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE invites
		SET expires_at = clock_timestamp()
		WHERE tenant_id = $1
		  AND lower(email::text) = lower($2::text)
		  AND accepted_at IS NULL
		  AND expires_at > clock_timestamp()`, tenantID, email)
	return err
}

// CreateInvite stores a pending invitation and returns its id.
func (r *Identity) CreateInvite(ctx context.Context, tenantID, email, role, tokenHash, invitedBy string, expiresAt time.Time) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO invites (tenant_id, email, role, token_hash, invited_by, expires_at)
		VALUES ($1, $2, $3, $4, NULLIF($5,'')::uuid, $6)
		RETURNING id`, tenantID, email, role, tokenHash, invitedBy, expiresAt).Scan(&id)
	return id, err
}

// LookupInvite returns a pending, unexpired invite without consuming it.
// Callers mark the invite accepted only after the accept branch succeeds,
// so a refusal (sign-in required, wrong account, already a member) leaves
// the token usable.
func (r *Identity) LookupInvite(ctx context.Context, tokenHash string) (tenantID, email, role string, err error) {
	return r.lookupInvite(ctx, tokenHash, false)
}

// LockInvite is LookupInvite with a row lock. Use it inside a transaction so
// two accepts of the same token cannot both commit.
func (r *Identity) LockInvite(ctx context.Context, tokenHash string) (tenantID, email, role string, err error) {
	return r.lookupInvite(ctx, tokenHash, true)
}

func (r *Identity) lookupInvite(ctx context.Context, tokenHash string, lock bool) (tenantID, email, role string, err error) {
	q := `
		SELECT tenant_id, email, role
		FROM invites
		WHERE token_hash = $1 AND accepted_at IS NULL AND expires_at > clock_timestamp()`
	if lock {
		q += ` FOR UPDATE`
	}
	err = r.Q.QueryRow(ctx, q, tokenHash).Scan(&tenantID, &email, &role)
	if db.IsNotFound(err) {
		return "", "", "", ErrTokenRevoked
	}
	return tenantID, email, role, err
}

// MarkInviteAccepted consumes a still-pending invite. ok is false when the
// token was already accepted or has expired.
func (r *Identity) MarkInviteAccepted(ctx context.Context, tokenHash string) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE invites SET accepted_at = clock_timestamp()
		WHERE token_hash = $1 AND accepted_at IS NULL AND expires_at > clock_timestamp()`, tokenHash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// SetPasswordIfUnset writes a first password only when the stored hash cannot
// verify (the inbound-mail "!" sentinel, or anything else that is not a PHC
// hash). A hash that starts with '$' is left untouched. updated is false when
// the row already has a real password or the user is gone.
func (r *Identity) SetPasswordIfUnset(ctx context.Context, userID, passwordHash string) (updated bool, err error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE users SET password_hash = $2, is_active = true
		WHERE id = $1::uuid AND left(password_hash, 1) <> '$'`, userID, passwordHash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// CreateUser inserts a new account. A duplicate email is a unique violation
// and does not change the existing password hash.
func (r *Identity) CreateUser(ctx context.Context, email, passwordHash, displayName string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, display_name)
		VALUES ($1, $2, $3)
		RETURNING id`, email, passwordHash, displayName).Scan(&id)
	return id, err
}

// AddMembership inserts a tenant membership. An existing row is left
// unchanged — role and is_active are not updated — and existed is true.
func (r *Identity) AddMembership(ctx context.Context, tenantID, userID, role string) (existed bool, err error) {
	tag, err := r.Q.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role)
		VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, user_id) DO NOTHING`, tenantID, userID, role)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 0, nil
}

// UpdateProfile replaces the caller's editable identity fields.
func (r *Identity) UpdateProfile(ctx context.Context, userID, displayName, title, phone, locale, timezone string) (User, error) {
	var u User
	err := r.Q.QueryRow(ctx, `
		UPDATE users
		SET display_name = $2, title = $3, phone = $4, locale = $5, timezone = $6
		WHERE id = $1
		RETURNING id, email, password_hash, display_name, title, phone, locale, timezone,
		          avatar_url, is_active, is_service_account, last_login_at`,
		userID, displayName, title, phone, locale, timezone).Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Title, &u.Phone, &u.Locale,
		&u.Timezone, &u.AvatarURL, &u.IsActive, &u.IsServiceAccount, &u.LastLoginAt)
	if db.IsNotFound(err) {
		return u, ErrUserUnknown
	}
	return u, err
}

// SetPasswordHash replaces the stored password hash.
func (r *Identity) SetPasswordHash(ctx context.Context, userID, passwordHash string) error {
	tag, err := r.Q.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, passwordHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUserUnknown
	}
	return nil
}

// SetAvatarURL stores the caller's avatar path. The bytes live outside Postgres.
func (r *Identity) SetAvatarURL(ctx context.Context, userID, avatarURL string) error {
	tag, err := r.Q.Exec(ctx, `UPDATE users SET avatar_url = $2 WHERE id = $1`, userID, avatarURL)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUserUnknown
	}
	return nil
}

// ListLiveSessions returns unexpired, unrevoked sessions for one user.
func (r *Identity) ListLiveSessions(ctx context.Context, userID string) ([]SessionInfo, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, tenant_id::text, user_agent, ip, expires_at, last_seen_at, created_at
		FROM sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > clock_timestamp()
		ORDER BY last_seen_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionInfo
	for rows.Next() {
		var s SessionInfo
		if err := rows.Scan(&s.ID, &s.TenantID, &s.UserAgent, &s.IP, &s.ExpiresAt, &s.LastSeenAt, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RevokeOwnedSession revokes one live session that belongs to userID.
// ok is false when the row is missing, already revoked, or owned by someone else.
func (r *Identity) RevokeOwnedSession(ctx context.Context, userID, sessionID string) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE sessions SET revoked_at = clock_timestamp()
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, sessionID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// MostRecentLiveSession returns the user's most recently touched live session.
// Cookie authentication touches the current session before dispatching the
// request, so this is the compatibility path for callers that do not yet pass
// the current session id to ChangePassword.
func (r *Identity) MostRecentLiveSession(ctx context.Context, userID string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text
		FROM sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > clock_timestamp()
		ORDER BY last_seen_at DESC, id DESC
		LIMIT 1`, userID).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrSessionExpired
	}
	return id, err
}

// RevokeOtherUserSessions revokes every live session for a user except keepID.
// An empty keepID revokes all sessions, as required after a password reset or
// a password change authenticated with an API token.
func (r *Identity) RevokeOtherUserSessions(ctx context.Context, userID, keepID string) (int64, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE sessions SET revoked_at = clock_timestamp()
		WHERE user_id = $1 AND revoked_at IS NULL
		  AND ($2::text = '' OR id <> NULLIF($2::text, '')::uuid)`, userID, keepID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// LatestUnusedPasswordReset returns when the newest still-open reset was
// created. A zero time means there is nothing to coalesce with.
func (r *Identity) LatestUnusedPasswordReset(ctx context.Context, userID string) (time.Time, error) {
	var created time.Time
	err := r.Q.QueryRow(ctx, `
		SELECT created_at
		FROM password_resets
		WHERE user_id = $1 AND used_at IS NULL AND expires_at > clock_timestamp()
		ORDER BY created_at DESC
		LIMIT 1`, userID).Scan(&created)
	if db.IsNotFound(err) {
		return time.Time{}, nil
	}
	return created, err
}

// InsertPasswordReset stores a hashed reset token and retires any still-open
// tokens for that user so only the latest link works.
func (r *Identity) InsertPasswordReset(ctx context.Context, userID, tokenHash string, expires time.Time) error {
	if _, err := r.Q.Exec(ctx, `
		UPDATE password_resets SET used_at = clock_timestamp()
		WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
		return err
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO password_resets (user_id, token_hash, expires_at)
		VALUES ($1, $2, $3)`, userID, tokenHash, expires)
	return err
}

// LockPasswordReset loads a reset row for update. ErrTokenRevoked means the
// hash is unknown. The caller decides expiry and used_at.
func (r *Identity) LockPasswordReset(ctx context.Context, tokenHash string) (userID string, expires time.Time, used *time.Time, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT user_id::text, expires_at, used_at
		FROM password_resets
		WHERE token_hash = $1
		FOR UPDATE`, tokenHash).Scan(&userID, &expires, &used)
	if db.IsNotFound(err) {
		return "", time.Time{}, nil, ErrTokenRevoked
	}
	return userID, expires, used, err
}

// MarkPasswordResetUsed consumes a still-open reset. ok is false when another
// transaction already consumed it.
func (r *Identity) MarkPasswordResetUsed(ctx context.Context, tokenHash string, at time.Time) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE password_resets SET used_at = $2
		WHERE token_hash = $1 AND used_at IS NULL`, tokenHash, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// UpsertAuthFactor stages a not-yet-confirmed authenticator secret. For an
// enabled factor, the active secret remains first in a versioned envelope and
// login continues to require it until EnableAuthFactor promotes the pending
// replacement. Legacy rows contain one raw base32 secret and remain readable.
func (r *Identity) UpsertAuthFactor(ctx context.Context, userID, secret string) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO auth_factors (user_id, secret, enabled)
		VALUES ($1, $2, false)
		ON CONFLICT (user_id) DO UPDATE
		SET secret = CASE
				WHEN auth_factors.enabled THEN
					$3 || CASE
						WHEN left(auth_factors.secret, length($3)) = $3
							THEN split_part(auth_factors.secret, ':', 2)
						ELSE auth_factors.secret
					END || ':' || EXCLUDED.secret
				ELSE EXCLUDED.secret
			END,
			enabled = auth_factors.enabled`,
		userID, secret, stagedAuthFactorPrefix)
	return err
}

// AuthFactor loads only the active authenticator. During replacement it hides
// the pending secret so login keeps enforcing the confirmed factor.
func (r *Identity) AuthFactor(ctx context.Context, userID string) (secret string, enabled bool, err error) {
	err = r.Q.QueryRow(ctx, `SELECT secret, enabled FROM auth_factors WHERE user_id = $1`, userID).
		Scan(&secret, &enabled)
	if db.IsNotFound(err) {
		return "", false, ErrNoAuthFactor
	}
	if err == nil && enabled && len(secret) > len(stagedAuthFactorPrefix) &&
		secret[:len(stagedAuthFactorPrefix)] == stagedAuthFactorPrefix {
		secret = authFactorPart(secret, 2)
	}
	return secret, enabled, err
}

// PendingAuthFactor loads the secret awaiting confirmation.
func (r *Identity) PendingAuthFactor(ctx context.Context, userID string) (string, error) {
	var secret string
	var enabled bool
	err := r.Q.QueryRow(ctx, `SELECT secret, enabled FROM auth_factors WHERE user_id = $1`, userID).
		Scan(&secret, &enabled)
	if db.IsNotFound(err) {
		return "", ErrNoAuthFactor
	}
	if err != nil {
		return "", err
	}
	if !enabled {
		return secret, nil
	}
	if len(secret) > len(stagedAuthFactorPrefix) &&
		secret[:len(stagedAuthFactorPrefix)] == stagedAuthFactorPrefix {
		if pending := authFactorPart(secret, 3); pending != "" {
			return pending, nil
		}
	}
	return "", ErrNoAuthFactor
}

// EnableAuthFactor atomically promotes the pending authenticator. A confirmed
// factor with no pending replacement is left untouched and reported missing.
func (r *Identity) EnableAuthFactor(ctx context.Context, userID string) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE auth_factors
		SET secret = CASE
				WHEN left(secret, length($2)) = $2 THEN split_part(secret, ':', 3)
				ELSE secret
			END,
			enabled = true,
			last_step = 0
		WHERE user_id = $1
		  AND (NOT enabled OR left(secret, length($2)) = $2)`,
		userID, stagedAuthFactorPrefix)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNoAuthFactor
	}
	return nil
}

// ClaimTOTPStep records step as the newest accepted timestep for userID.
// ok is false when step was already used or is older than the stored one, so
// two API replicas cannot both accept the same code.
func (r *Identity) ClaimTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE auth_factors
		SET last_step = $2
		WHERE user_id = $1 AND last_step < $2`, userID, step)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func authFactorPart(value string, part int) string {
	start := 0
	current := 1
	for i := 0; i <= len(value); i++ {
		if i < len(value) && value[i] != ':' {
			continue
		}
		if current == part {
			return value[start:i]
		}
		current++
		start = i + 1
	}
	return ""
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
