package repo

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ErrTenantSlugNotFound lets the mail gateway report "wrong tenant slug"
// distinctly from a store failure.
var ErrTenantSlugNotFound = errors.New("repo: tenant slug not found")

// EmailInRoutes: inbound e-mail gateway SQL (Day 14). The ledger doubles as
// the idempotency key (Message-ID is unique per tenant) and the audit trail
// of what arrived and what it became.
type EmailInRoutes struct{ Q db.Querier }

// NewEmailIn builds the inbound mail store.
func NewEmailIn(q db.Querier) *EmailInRoutes { return &EmailInRoutes{Q: q} }

// TenantBySlug resolves the tenant that owns the mailbox.
func (r *EmailInRoutes) TenantBySlug(ctx context.Context, slug string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `SELECT id::text FROM tenants WHERE slug = $1`, slug).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrTenantSlugNotFound
	}
	return id, err
}

// EnsureRequester returns the tenant user for an inbound sender, creating a
// password-less requester account when the address is new. The hash
// "!" can never verify, so imported accounts cannot log in until the invite
// flow sets a real password — inbound mail must not hand out identities.
func (r *EmailInRoutes) EnsureRequester(ctx context.Context, tenantID, email, name string) (string, error) {
	var id string
	// DO UPDATE (not DO NOTHING) so the RETURNING always yields the id and an
	// existing account that is new to *this tenant* still gets a membership.
	// The display name must be a real value on the insert tuple even when the
	// row will not be written (NOT NULL is checked before conflict handling):
	// fall back to the local part of the address, and never overwrite an
	// existing name — inbound mail cannot rename people.
	err := r.Q.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash)
		VALUES ($1::text, COALESCE(NULLIF($2, ''), split_part($1, '@', 1)), '!')
		ON CONFLICT (email) DO UPDATE SET display_name = users.display_name
		RETURNING id::text`, email, name).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, 'requester')
		ON CONFLICT (tenant_id, user_id) DO NOTHING`, tenantID, id); err != nil {
		return "", err
	}
	return id, nil
}

// MembershipAuthorization returns the sender's role and any tenant-defined
// permission override after EnsureRequester has guaranteed membership exists.
func (r *EmailInRoutes) MembershipAuthorization(ctx context.Context, tenantID, userID string) (string, []string, error) {
	var (
		role        string
		permissions []string
	)
	err := r.Q.QueryRow(ctx, `
		SELECT m.role, COALESCE(r.permissions, ARRAY[]::text[])
		FROM memberships m
		LEFT JOIN roles r ON r.tenant_id = m.tenant_id AND r.name = m.role
		WHERE m.tenant_id = $1 AND m.user_id = $2::uuid AND m.is_active`,
		tenantID, userID).Scan(&role, &permissions)
	return role, permissions, err
}

// LedgerInsert claims a Message-ID for this tenant. dup=true means somebody
// (this or a past poll) already processed the message.
func (r *EmailInRoutes) LedgerInsert(ctx context.Context, tenantID, messageID, sender, subject, mailbox string, uid int64) (id string, dup bool, err error) {
	err = r.Q.QueryRow(ctx, `
		INSERT INTO email_ingestions (tenant_id, message_id, sender, subject, mailbox, uid)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, message_id) DO NOTHING
		RETURNING id::text`, tenantID, messageID, sender, subject, mailbox, uid).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, false, nil
}

// EmailIngestion is one line of the inbound ledger: what arrived and what
// it became. Operations asks "where is the mail I sent?"; this answers it.
type EmailIngestion struct {
	ID        string    `json:"id"`
	MessageID string    `json:"message_id"`
	Sender    string    `json:"sender"`
	Subject   string    `json:"subject"`
	Status    string    `json:"status"`
	TicketID  string    `json:"ticket_id,omitempty"`
	TicketNo  string    `json:"ticket_number,omitempty"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ListEmailIngestions returns the newest ledger rows for a tenant.
func (r *EmailInRoutes) ListEmailIngestions(ctx context.Context, tenantID string, limit int) ([]EmailIngestion, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.Q.Query(ctx, `
		SELECT e.id::text, e.message_id, e.sender, e.subject, e.status,
		       COALESCE(e.ticket_id::text, ''), COALESCE(t.number, ''), e.error,
		       e.created_at, e.updated_at
		FROM email_ingestions e
		LEFT JOIN tickets t ON t.id = e.ticket_id
		WHERE e.tenant_id = $1
		ORDER BY e.created_at DESC LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EmailIngestion{}
	for rows.Next() {
		var g EmailIngestion
		if err := rows.Scan(&g.ID, &g.MessageID, &g.Sender, &g.Subject, &g.Status,
			&g.TicketID, &g.TicketNo, &g.Error, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// MemberByEmail returns an active member of the tenant. An unknown address
// yields empty id and a nil error — inbound mail must not treat that as a
// store failure, and it must not create the user.
func (r *EmailInRoutes) MemberByEmail(ctx context.Context, tenantID, email string) (id, role string, permissions []string, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT u.id::text, m.role, COALESCE(r.permissions, ARRAY[]::text[])
		FROM users u
		JOIN memberships m ON m.user_id = u.id AND m.tenant_id = $1 AND m.is_active
		LEFT JOIN roles r ON r.tenant_id = m.tenant_id AND r.name = m.role
		WHERE u.email = $2::citext AND u.is_active`, tenantID, email).Scan(&id, &role, &permissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", []string{}, nil
	}
	if err != nil {
		return "", "", nil, err
	}
	if permissions == nil {
		permissions = []string{}
	}
	return id, role, permissions, nil
}

// EnsureReplyToken returns the stable plus-address token for one recipient
// on one ticket, creating it when this is the first outbound notice.
func (r *EmailInRoutes) EnsureReplyToken(ctx context.Context, tenantID, ticketID, userID, token string) (string, error) {
	var out string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_reply_tokens (tenant_id, ticket_id, user_id, token)
		VALUES ($1, $2::uuid, $3::uuid, $4)
		ON CONFLICT (tenant_id, ticket_id, user_id) DO UPDATE
		SET token = ticket_reply_tokens.token
		RETURNING token`, tenantID, ticketID, userID, token).Scan(&out)
	return out, err
}

// LookupReplyToken resolves a plus-address token to the user and ticket it
// authorizes. ok is false when the token is unknown in this tenant.
func (r *EmailInRoutes) LookupReplyToken(ctx context.Context, tenantID, token string) (ticketID, userID string, ok bool, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT ticket_id::text, user_id::text
		FROM ticket_reply_tokens
		WHERE tenant_id = $1 AND token = $2`, tenantID, token).Scan(&ticketID, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return ticketID, userID, true, nil
}

// TicketIDByNumber resolves a ticket number inside the tenant. An unknown
// number returns "" and a nil error.
func (r *EmailInRoutes) TicketIDByNumber(ctx context.Context, tenantID, number string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM tickets WHERE tenant_id = $1 AND number = $2`, tenantID, number).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// FollowMerged walks merged_into_id and returns the furthest target. A ticket
// that was not merged returns its own id. Cycles stop after eight hops.
func (r *EmailInRoutes) FollowMerged(ctx context.Context, tenantID, ticketID string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		WITH RECURSIVE walk AS (
			SELECT id, merged_into_id, 0 AS n
			FROM tickets
			WHERE tenant_id = $1 AND id = $2::uuid
			UNION ALL
			SELECT t.id, t.merged_into_id, w.n + 1
			FROM tickets t
			JOIN walk w ON t.id = w.merged_into_id AND t.tenant_id = $1
			WHERE w.merged_into_id IS NOT NULL AND w.n < 8
		)
		SELECT id::text FROM walk ORDER BY n DESC LIMIT 1`, tenantID, ticketID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ticketID, nil
	}
	return id, err
}

// LedgerResult records the outcome for a claimed message.
func (r *EmailInRoutes) LedgerResult(ctx context.Context, id, status, ticketID, errMsg string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE email_ingestions
		SET status = $2, ticket_id = NULLIF($3, '')::uuid, error = $4, updated_at = clock_timestamp()
		WHERE id = $1::uuid`, id, status, ticketID, errMsg)
	return err
}
