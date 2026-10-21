package repo

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ErrMacroNotFound indicates the requested macro does not exist in this tenant.
var ErrMacroNotFound = errors.New("macro not found")

// ErrMacroConflict indicates a name is already owned by a macro the caller
// must not overwrite.
var ErrMacroConflict = errors.New("macro name conflicts with an existing macro")

// ErrChecklistNotFound indicates the requested checklist item does not exist.
var ErrChecklistNotFound = errors.New("checklist item not found")

// Macro represents a canned response template with optional field actions.
type Macro struct {
	ID                string          `json:"id"`
	TenantID          string          `json:"tenant_id,omitempty"`
	OwnerID           *string         `json:"owner_id,omitempty"`
	Name              string          `json:"name"`
	Visibility        string          `json:"visibility"`
	BodyTemplate      string          `json:"body_template"`
	CommentVisibility string          `json:"comment_visibility"`
	Actions           json.RawMessage `json:"actions"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// ChecklistItem is one step in a ticket's operational runbook/checklist.
type ChecklistItem struct {
	ID        string     `json:"id"`
	TenantID  string     `json:"tenant_id,omitempty"`
	TicketID  string     `json:"ticket_id"`
	Position  int        `json:"position"`
	Title     string     `json:"title"`
	Required  bool       `json:"required"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
	DoneBy    *string    `json:"done_by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// TimeEntry is one logged work entry on a ticket.
type TimeEntry struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id,omitempty"`
	TicketID  string    `json:"ticket_id"`
	UserID    string    `json:"user_id"`
	UserName  string    `json:"user_name,omitempty"`
	Minutes   int       `json:"minutes"`
	Billable  bool      `json:"billable"`
	WorkDate  string    `json:"work_date"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// ListMacros returns all shared macros plus personal macros owned by viewerID.
func (r *Tickets) ListMacros(ctx context.Context, tenantID, viewerID string) ([]Macro, error) {
	return r.ListMacrosForViewer(ctx, tenantID, viewerID, false)
}

// ListMacrosForViewer returns shared macros and personal macros owned by
// viewerID. includeAll is retained for caller compatibility; personal macros
// are always owner-only, including for administrators.
func (r *Tickets) ListMacrosForViewer(ctx context.Context, tenantID, viewerID string, includeAll bool) ([]Macro, error) {
	_ = includeAll
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, tenant_id::text, owner_id::text, name::text, visibility,
		       body_template, comment_visibility, actions, created_at, updated_at
		FROM macros
		WHERE tenant_id = $1
		  AND (visibility = 'shared' OR ($2 <> '' AND owner_id::text = $2))
		ORDER BY name`, tenantID, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Macro{}
	for rows.Next() {
		var m Macro
		if err := rows.Scan(&m.ID, &m.TenantID, &m.OwnerID, &m.Name, &m.Visibility,
			&m.BodyTemplate, &m.CommentVisibility, &m.Actions, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetMacro loads one macro by ID or name inside the tenant.
func (r *Tickets) GetMacro(ctx context.Context, tenantID, idOrName string) (Macro, error) {
	return r.GetMacroAuthorized(ctx, tenantID, idOrName, "", false)
}

// GetMacroForViewer loads shared macros plus the viewer's personal macros.
func (r *Tickets) GetMacroForViewer(ctx context.Context, tenantID, idOrName, viewerID string) (Macro, error) {
	return r.GetMacroAuthorized(ctx, tenantID, idOrName, viewerID, false)
}

// GetMacroAuthorized returns a shared macro or one owned by viewerID.
// includeAll is retained for caller compatibility; personal macros remain
// owner-only.
func (r *Tickets) GetMacroAuthorized(ctx context.Context, tenantID, idOrName, viewerID string, includeAll bool) (Macro, error) {
	_ = includeAll
	var m Macro
	err := r.Q.QueryRow(ctx, `
		SELECT id::text, tenant_id::text, owner_id::text, name::text, visibility,
		       body_template, comment_visibility, actions, created_at, updated_at
		FROM macros
		WHERE tenant_id = $1 AND (id::text = $2 OR lower(name::text) = lower($2))
		  AND (visibility = 'shared' OR ($3 <> '' AND owner_id::text = $3))`,
		tenantID, idOrName, viewerID).Scan(&m.ID, &m.TenantID, &m.OwnerID, &m.Name, &m.Visibility,
		&m.BodyTemplate, &m.CommentVisibility, &m.Actions, &m.CreatedAt, &m.UpdatedAt)
	if db.IsNotFound(err) {
		return m, ErrMacroNotFound
	}
	return m, err
}

// UpsertMacro inserts or updates a macro by (tenant_id, name).
func (r *Tickets) UpsertMacro(ctx context.Context, m Macro) (Macro, error) {
	if len(m.Actions) == 0 {
		m.Actions = json.RawMessage(`{}`)
	}
	var owner any
	if m.OwnerID != nil && *m.OwnerID != "" {
		owner = *m.OwnerID
	}
	var out Macro
	err := r.Q.QueryRow(ctx, `
		INSERT INTO macros (tenant_id, owner_id, name, visibility, body_template, comment_visibility, actions)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    visibility = EXCLUDED.visibility,
		    body_template = EXCLUDED.body_template,
		    comment_visibility = EXCLUDED.comment_visibility,
		    actions = EXCLUDED.actions,
		    updated_at = clock_timestamp()
		WHERE macros.visibility = EXCLUDED.visibility
		  AND (EXCLUDED.visibility = 'shared' OR macros.owner_id = EXCLUDED.owner_id)
		RETURNING id::text, tenant_id::text, owner_id::text, name::text, visibility,
		          body_template, comment_visibility, actions, created_at, updated_at`,
		m.TenantID, owner, m.Name, m.Visibility, m.BodyTemplate, m.CommentVisibility, m.Actions,
	).Scan(&out.ID, &out.TenantID, &out.OwnerID, &out.Name, &out.Visibility,
		&out.BodyTemplate, &out.CommentVisibility, &out.Actions, &out.CreatedAt, &out.UpdatedAt)
	if db.IsNotFound(err) {
		return out, ErrMacroConflict
	}
	return out, err
}

// DeleteMacro removes a macro by ID or name inside the tenant.
func (r *Tickets) DeleteMacro(ctx context.Context, tenantID, idOrName string) error {
	return r.DeleteMacroAuthorized(ctx, tenantID, idOrName, "", false)
}

// DeleteMacroForViewer removes a shared macro or one personal macro owned by
// viewerID.
func (r *Tickets) DeleteMacroForViewer(ctx context.Context, tenantID, idOrName, viewerID string) error {
	return r.DeleteMacroAuthorized(ctx, tenantID, idOrName, viewerID, false)
}

// DeleteMacroAuthorized removes a shared macro or one owned by viewerID.
// includeAll is retained for caller compatibility; personal macros remain
// owner-only.
func (r *Tickets) DeleteMacroAuthorized(ctx context.Context, tenantID, idOrName, viewerID string, includeAll bool) error {
	_ = includeAll
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM macros
		WHERE tenant_id = $1 AND (id::text = $2 OR lower(name::text) = lower($2))
		  AND (visibility = 'shared' OR ($3 <> '' AND owner_id::text = $3))`,
		tenantID, idOrName, viewerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrMacroNotFound
	}
	return nil
}

// ListChecklist returns a ticket's checklist items ordered by position, created_at.
func (r *Tickets) ListChecklist(ctx context.Context, tenantID, ticketID string) ([]ChecklistItem, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, tenant_id::text, ticket_id::text, position, title, required,
		       done_at, done_by::text, created_at, updated_at
		FROM ticket_checklist_items
		WHERE tenant_id = $1 AND ticket_id = $2::uuid
		ORDER BY position, created_at, id`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChecklistItem{}
	for rows.Next() {
		var c ChecklistItem
		if err := rows.Scan(&c.ID, &c.TenantID, &c.TicketID, &c.Position, &c.Title,
			&c.Required, &c.DoneAt, &c.DoneBy, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RequiredChecklistOpenCount returns how many required checklist items on ticketID remain unchecked.
func (r *Tickets) RequiredChecklistOpenCount(ctx context.Context, tenantID, ticketID string) (int, error) {
	var n int
	err := r.Q.QueryRow(ctx, `
		SELECT count(*) FROM ticket_checklist_items
		WHERE tenant_id = $1 AND ticket_id = $2::uuid AND required AND done_at IS NULL`,
		tenantID, ticketID).Scan(&n)
	return n, err
}

// AddChecklistItem appends or updates a checklist item on a ticket.
func (r *Tickets) AddChecklistItem(ctx context.Context, item ChecklistItem) (ChecklistItem, error) {
	var out ChecklistItem
	if item.ID != "" {
		err := r.Q.QueryRow(ctx, `
			UPDATE ticket_checklist_items
			SET title = $4, position = $5, required = $6, updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND ticket_id = $2::uuid AND id::text = $3
			RETURNING id::text, tenant_id::text, ticket_id::text, position, title, required,
			          done_at, done_by::text, created_at, updated_at`,
			item.TenantID, item.TicketID, item.ID, item.Title, item.Position, item.Required,
		).Scan(&out.ID, &out.TenantID, &out.TicketID, &out.Position, &out.Title,
			&out.Required, &out.DoneAt, &out.DoneBy, &out.CreatedAt, &out.UpdatedAt)
		if db.IsNotFound(err) {
			return out, ErrChecklistNotFound
		}
		return out, err
	}
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_checklist_items (tenant_id, ticket_id, position, title, required)
		VALUES ($1, $2::uuid, $3, $4, $5)
		RETURNING id::text, tenant_id::text, ticket_id::text, position, title, required,
		          done_at, done_by::text, created_at, updated_at`,
		item.TenantID, item.TicketID, item.Position, item.Title, item.Required,
	).Scan(&out.ID, &out.TenantID, &out.TicketID, &out.Position, &out.Title,
		&out.Required, &out.DoneAt, &out.DoneBy, &out.CreatedAt, &out.UpdatedAt)
	return out, err
}

// ToggleChecklistItem sets or clears done_at/done_by on a checklist item.
func (r *Tickets) ToggleChecklistItem(ctx context.Context, tenantID, ticketID, itemID, actorID string, done bool, now time.Time) (ChecklistItem, error) {
	var doneAt any
	var doneBy any
	if done {
		doneAt = now
		if actorID != "" {
			doneBy = actorID
		}
	}
	var out ChecklistItem
	err := r.Q.QueryRow(ctx, `
		UPDATE ticket_checklist_items
		SET done_at = $4, done_by = $5::uuid, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND ticket_id = $2::uuid AND id::text = $3
		RETURNING id::text, tenant_id::text, ticket_id::text, position, title, required,
		          done_at, done_by::text, created_at, updated_at`,
		tenantID, ticketID, itemID, doneAt, doneBy,
	).Scan(&out.ID, &out.TenantID, &out.TicketID, &out.Position, &out.Title,
		&out.Required, &out.DoneAt, &out.DoneBy, &out.CreatedAt, &out.UpdatedAt)
	if db.IsNotFound(err) {
		return out, ErrChecklistNotFound
	}
	return out, err
}

// DeleteChecklistItem removes a checklist item.
func (r *Tickets) DeleteChecklistItem(ctx context.Context, tenantID, ticketID, itemID string) error {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_checklist_items
		WHERE tenant_id = $1 AND ticket_id = $2::uuid AND id::text = $3`,
		tenantID, ticketID, itemID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrChecklistNotFound
	}
	return nil
}

// AddTimeEntry records a work log entry on a ticket.
func (r *Tickets) AddTimeEntry(ctx context.Context, e TimeEntry) (TimeEntry, error) {
	var out TimeEntry
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_time_entries (tenant_id, ticket_id, user_id, minutes, billable, work_date, note)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5, COALESCE(NULLIF($6, '')::date, CURRENT_DATE), $7)
		RETURNING id::text, tenant_id::text, ticket_id::text, user_id::text, minutes, billable,
		          work_date::text, note, created_at`,
		e.TenantID, e.TicketID, e.UserID, e.Minutes, e.Billable, e.WorkDate, e.Note,
	).Scan(&out.ID, &out.TenantID, &out.TicketID, &out.UserID, &out.Minutes, &out.Billable,
		&out.WorkDate, &out.Note, &out.CreatedAt)
	return out, err
}

// ListTimeEntries lists work logs for a ticket ordered newest first.
func (r *Tickets) ListTimeEntries(ctx context.Context, tenantID, ticketID string) ([]TimeEntry, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT te.id::text, te.tenant_id::text, te.ticket_id::text, te.user_id::text,
		       COALESCE(NULLIF(u.display_name, ''), u.email::text, ''),
		       te.minutes, te.billable, te.work_date::text, te.note, te.created_at
		FROM ticket_time_entries te
		LEFT JOIN users u ON u.id = te.user_id
		WHERE te.tenant_id = $1 AND te.ticket_id = $2::uuid
		ORDER BY te.created_at DESC, te.id DESC`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TimeEntry{}
	for rows.Next() {
		var e TimeEntry
		if err := rows.Scan(&e.ID, &e.TenantID, &e.TicketID, &e.UserID, &e.UserName,
			&e.Minutes, &e.Billable, &e.WorkDate, &e.Note, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
