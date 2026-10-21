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

// LedgerResult records the outcome for a claimed message.
func (r *EmailInRoutes) LedgerResult(ctx context.Context, id, status, ticketID, errMsg string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE email_ingestions
		SET status = $2, ticket_id = NULLIF($3, '')::uuid, error = $4, updated_at = clock_timestamp()
		WHERE id = $1::uuid`, id, status, ticketID, errMsg)
	return err
}
