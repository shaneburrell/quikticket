package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Ticket-domain errors that handlers map onto problem+json codes.
var (
	ErrTicketNotFound = errors.New("tickets: not found")
	ErrTypeNotFound   = errors.New("tickets: unknown ticket type")
	ErrNumberConflict = errors.New("tickets: number already exists")
	ErrLinkSelf       = errors.New("tickets: a ticket cannot link to itself")
	// ErrLinkExists marks a partial-unique clash (second parent_of /
	// duplicate_of original for one ticket).
	ErrLinkExists       = errors.New("tickets: link already exists")
	ErrAttachmentAbsent = errors.New("tickets: attachment not found")
)

// TicketType is a workflow-bearing kind of ticket (incident, request, problem, …).
type TicketType struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Label           string `json:"label"`
	Prefix          string `json:"prefix"`
	Description     string `json:"description"`
	IsIncident      bool   `json:"is_incident"`
	DefaultPriority string `json:"default_priority"`
	IsActive        bool   `json:"is_active"`
	Sort            int    `json:"sort"`
}

// Status is one state in a type's workflow. Category drives SLA/dashboard behaviour.
type Status struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Label     string `json:"label"`
	Category  string `json:"category"`
	IsDefault bool   `json:"is_default"`
	IsFinal   bool   `json:"is_final"`
	Sort      int    `json:"sort"`
}

// Transition is a permitted workflow edge plus the guards the service enforces.
type Transition struct {
	ID              string          `json:"id"`
	FromStatus      string          `json:"from_status"`
	ToStatus        string          `json:"to_status"`
	Label           string          `json:"label"`
	Permission      string          `json:"permission"`
	RequiredFields  []string        `json:"required_fields"`
	Conditions      json.RawMessage `json:"conditions"`
	CommentRequired bool            `json:"comment_required"`
	Sort            int             `json:"sort"`
}

// FieldDef describes an admin-defined custom field. Values live in tickets.custom_fields.
type FieldDef struct {
	ID               string          `json:"id"`
	Key              string          `json:"key"`
	Label            string          `json:"label"`
	Kind             string          `json:"kind"`
	Options          json.RawMessage `json:"options"`
	HelpText         string          `json:"help_text"`
	DefaultValue     string          `json:"default_value"`
	RequiredOnCreate bool            `json:"required_on_create"`
	ShowInList       bool            `json:"show_in_list"`
	IsActive         bool            `json:"is_active"`
	Sort             int             `json:"sort"`
}

// Ticket is a row of the ticket aggregate. Names/emails are joined in for the API so
// the web and MCP clients do not need a second round trip per person.
type Ticket struct {
	ID              string          `json:"id"`
	TicketTypeID    string          `json:"ticket_type_id"`
	TypeName        string          `json:"ticket_type"`
	TypeLabel       string          `json:"ticket_type_label"`
	Number          string          `json:"number"`
	Status          string          `json:"status"`
	Title           string          `json:"title"`
	Description     string          `json:"description"`
	Impact          string          `json:"impact"`
	Urgency         string          `json:"urgency"`
	Priority        string          `json:"priority"`
	Category        string          `json:"category"`
	Subcategory     string          `json:"subcategory"`
	Tags            []string        `json:"tags"`
	CustomFields    json.RawMessage `json:"custom_fields"`
	RequesterID     *string         `json:"requester_id,omitempty"`
	AssigneeID      *string         `json:"assignee_id,omitempty"`
	OpenedBy        *string         `json:"opened_by,omitempty"`
	Source          string          `json:"source"`
	FirstResponseAt *time.Time      `json:"first_response_at,omitempty"`
	DueAt           *time.Time      `json:"due_at,omitempty"`
	ResolvedAt      *time.Time      `json:"resolved_at,omitempty"`
	ResolvedBy      *string         `json:"resolved_by,omitempty"`
	ClosedAt        *time.Time      `json:"closed_at,omitempty"`
	ClosedBy        *string         `json:"closed_by,omitempty"`
	SnoozedUntil    *time.Time      `json:"snoozed_until,omitempty"`
	MergedIntoID    *string         `json:"merged_into_id,omitempty"`
	MergedIntoNo    string          `json:"merged_into_number,omitempty"`
	Version         int             `json:"version"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`

	RequesterName  string `json:"requester_name,omitempty"`
	RequesterEmail string `json:"requester_email,omitempty"`
	AssigneeName   string `json:"assignee_name,omitempty"`
	AssigneeEmail  string `json:"assignee_email,omitempty"`
	StatusCategory string `json:"status_category"`

	QueueID   string `json:"queue_id,omitempty"`
	QueueName string `json:"queue_name,omitempty"`
	GroupID   string `json:"group_id,omitempty"`
	GroupName string `json:"group_name,omitempty"`
}

// Comment is a public reply, an internal work note, or a system entry.
type Comment struct {
	ID         string     `json:"id"`
	TicketID   string     `json:"ticket_id"`
	AuthorID   *string    `json:"author_id,omitempty"`
	AuthorName string     `json:"author_name,omitempty"`
	Email      string     `json:"email,omitempty"`
	Body       string     `json:"body"`
	Visibility string     `json:"visibility"`
	Kind       string     `json:"kind"`
	EditedAt   *time.Time `json:"edited_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Activity is one immutable line of the timeline.
type Activity struct {
	ID         string          `json:"id"`
	ActorID    *string         `json:"actor_id,omitempty"`
	ActorEmail string          `json:"actor_email,omitempty"`
	Via        string          `json:"via"`
	Action     string          `json:"action"`
	Field      string          `json:"field,omitempty"`
	OldValue   string          `json:"old_value,omitempty"`
	NewValue   string          `json:"new_value,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

// Link relates two tickets. Only one direction is stored; the inverse is derived.
type Link struct {
	ID            string `json:"id"`
	SourceID      string `json:"source_id"`
	TargetID      string `json:"target_id"`
	TargetNumber  string `json:"target_number"`
	TargetTitle   string `json:"target_title"`
	TargetStatus  string `json:"target_status"`
	Kind          string `json:"kind"`
	InverseNumber string `json:"source_number,omitempty"`
}

// Attachment metadata; bytes live behind StorageKey.
type Attachment struct {
	ID          string    `json:"id"`
	TicketID    string    `json:"ticket_id"`
	FileName    string    `json:"file_name"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	StorageKey  string    `json:"-"`
	UploadedBy  *string   `json:"uploaded_by,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// OutboxEvent is written in the same transaction as the mutation it describes.
type OutboxEvent struct {
	TenantID      string
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       json.RawMessage
	Headers       json.RawMessage
}

// Tickets is the SQL for the ticket module.
type Tickets struct{ Q db.Querier }

// NewTickets builds a Tickets repository on the given querier (pool or tx).
func NewTickets(q db.Querier) *Tickets { return &Tickets{Q: q} }

const ticketColumns = `
	t.id, t.ticket_type_id, ty.name, ty.label, t.number, t.status, t.title, t.description,
	t.impact, t.urgency, t.priority, t.category, t.subcategory, t.tags, t.custom_fields,
	t.requester_id, t.assignee_id, t.opened_by, t.source, t.first_response_at, t.due_at,
	t.resolved_at, t.resolved_by, t.closed_at, t.closed_by, t.snoozed_until,
	t.merged_into_id, coalesce(mt.number, ''), t.version,
	t.created_at, t.updated_at,
	coalesce(r.display_name, ''), coalesce(r.email, ''),
	coalesce(a.display_name, ''), coalesce(a.email, ''), st.category,
	coalesce(q.id::text, ''), coalesce(q.name, ''), coalesce(gp.id::text, ''), coalesce(gp.name, '')`

const ticketFrom = `
	FROM tickets t
	JOIN ticket_types ty ON ty.id = t.ticket_type_id
	JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
	LEFT JOIN users r ON r.id = t.requester_id
	LEFT JOIN users a ON a.id = t.assignee_id
	LEFT JOIN queues q ON q.id = t.queue_id
	LEFT JOIN groups gp ON gp.id = t.group_id
	LEFT JOIN tickets mt ON mt.id = t.merged_into_id`

func (r *Tickets) scanTicket(row pgx.Row) (Ticket, error) {
	var (
		t    Ticket
		tags []string
	)
	err := row.Scan(
		&t.ID, &t.TicketTypeID, &t.TypeName, &t.TypeLabel, &t.Number, &t.Status, &t.Title,
		&t.Description, &t.Impact, &t.Urgency, &t.Priority, &t.Category, &t.Subcategory,
		&tags, &t.CustomFields, &t.RequesterID, &t.AssigneeID, &t.OpenedBy, &t.Source,
		&t.FirstResponseAt, &t.DueAt, &t.ResolvedAt, &t.ResolvedBy, &t.ClosedAt,
		&t.ClosedBy, &t.SnoozedUntil, &t.MergedIntoID, &t.MergedIntoNo,
		&t.Version, &t.CreatedAt, &t.UpdatedAt,
		&t.RequesterName, &t.RequesterEmail, &t.AssigneeName, &t.AssigneeEmail,
		&t.StatusCategory, &t.QueueID, &t.QueueName, &t.GroupID, &t.GroupName,
	)
	t.Tags = tags
	if db.IsNotFound(err) {
		return t, ErrTicketNotFound
	}
	return t, err
}

// GetTicket loads one ticket by id or human number. When viewer is non-empty the row
// must belong to that user (requester or participant), and a miss is reported exactly
// like "does not exist" so requesters cannot probe for other people's tickets.
func (r *Tickets) GetTicket(ctx context.Context, tenantID, idOrNumber, viewer string) (Ticket, error) {
	return r.GetTicketVisible(ctx, tenantID, idOrNumber, viewer, "")
}

// ticketPred matches a ticket by primary key when ref is a UUID and by human
// number otherwise. Comparing id::text OR number cannot use the primary key.
func ticketPred(alias, ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	idCol, numCol := "id", "number"
	if alias != "" {
		idCol = alias + ".id"
		numCol = alias + ".number"
	}
	if _, err := uuid.Parse(ref); err == nil {
		return idCol + " = $2::uuid", ref
	}
	return numCol + " = $2", ref
}

func appendVisibility(q string, args []any, ownOnlyViewer, restrictedViewer string) (string, []any) {
	if ownOnlyViewer != "" {
		args = append(args, ownOnlyViewer)
		n := len(args)
		q += fmt.Sprintf(` AND (t.requester_id = $%d::uuid OR EXISTS (
		              SELECT 1 FROM ticket_participants p
		              WHERE p.ticket_id = t.id AND p.user_id = $%d::uuid))`, n, n)
	}
	if restrictedViewer != "" {
		args = append(args, restrictedViewer)
		n := len(args)
		q += fmt.Sprintf(` AND (q.id IS NULL OR NOT q.restricted OR EXISTS (
		              SELECT 1
		              FROM queues q2
		              JOIN group_members gm ON gm.group_id = q2.group_id AND gm.tenant_id = q2.tenant_id
		              WHERE q2.id = t.queue_id AND q2.tenant_id = t.tenant_id
		                AND gm.user_id = $%d::uuid))`, n)
	}
	return q, args
}

// GetTicketVisible loads one ticket while independently enforcing own-only and
// restricted-queue visibility. Keeping the two viewers separate matters for staff:
// an agent may read every unrestricted queue without being allowed to inspect a
// restricted queue owned by another group.
func (r *Tickets) GetTicketVisible(ctx context.Context, tenantID, idOrNumber, ownOnlyViewer, restrictedViewer string) (Ticket, error) {
	pred, ref := ticketPred("t", idOrNumber)
	q := fmt.Sprintf(`SELECT %s %s WHERE t.tenant_id = $1 AND %s`, ticketColumns, ticketFrom, pred)
	args := []any{tenantID, ref}
	q, args = appendVisibility(q, args, ownOnlyViewer, restrictedViewer)
	return r.scanTicket(r.Q.QueryRow(ctx, q, args...))
}

// GetTicketForUpdate locks a ticket inside a transaction so two transitions cannot both
// read the same starting state.
// Lock shape: tickets table only, predicate touches no column an updater can
// change. The wide projection below joins ticket_statuses on t.status; when a
// blocked FOR UPDATE re-checks a row another tx just committed, that re-check
// (with RLS policies bound to app.tenant_id) silently DROPS the updated row —
// the wide shape returns zero rows and a normal race reads as "no such ticket".
// Lock narrow, then re-read wide: the second statement sees the committed
// version under read-committed, so the caller gets real state and a sane 422.
func (r *Tickets) GetTicketForUpdate(ctx context.Context, tenantID, id, ownOnlyViewer, restrictedViewer string) (Ticket, error) {
	pred, ref := ticketPred("", id)
	var locked string
	err := r.Q.QueryRow(ctx, `
		SELECT id FROM tickets
		WHERE tenant_id = $1 AND `+pred+`
		FOR UPDATE`, tenantID, ref).Scan(&locked)
	if err != nil {
		// Without this map, every mutation on an unknown ref (transition,
		// update, withdraw) surfaced the driver's ErrNoRows and the caller's
		// ErrTicketNotFound check missed it: 500s where GET answers 404.
		if db.IsNotFound(err) {
			return Ticket{}, ErrTicketNotFound
		}
		return Ticket{}, err
	}
	// Visibility is applied on the wide read, not the lock. The lock predicate
	// stays on tickets alone so a concurrent status change cannot make FOR
	// UPDATE re-check drop the row. A caller who cannot read the ticket gets
	// the same not-found answer as GetTicketVisible.
	q := fmt.Sprintf(`SELECT %s %s WHERE t.tenant_id = $1 AND t.id = $2::uuid`, ticketColumns, ticketFrom)
	args := []any{tenantID, locked}
	q, args = appendVisibility(q, args, ownOnlyViewer, restrictedViewer)
	tkt, err := r.scanTicket(r.Q.QueryRow(ctx, q, args...))
	if errors.Is(err, ErrTicketNotFound) {
		return Ticket{}, ErrTicketNotFound
	}
	return tkt, err
}

// NextTicketNumber allocates the next human key for a type, e.g. INC-1042.
func (r *Tickets) NextTicketNumber(ctx context.Context, tenantID, typeID, prefix string) (string, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_counters (tenant_id, ticket_type_id)
		VALUES ($1, $2)
		ON CONFLICT (tenant_id, ticket_type_id)
		DO UPDATE SET last_value = ticket_counters.last_value + 1
		RETURNING last_value`, tenantID, typeID).Scan(&n)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%d", prefix, n), nil
}

// InsertTicketArgs is the create payload after validation.
type InsertTicketArgs struct {
	TenantID     string
	TicketTypeID string
	Number       string
	Status       string
	Title        string
	Description  string
	Impact       string
	Urgency      string
	Priority     string
	Category     string
	Subcategory  string
	Tags         []string
	CustomFields json.RawMessage
	RequesterID  *string
	AssigneeID   *string
	OpenedBy     *string
	Source       string
	DueAt        *time.Time
	Participants []string
}

// InsertTicket creates the row; the caller has already resolved type, number and status.
func (r *Tickets) InsertTicket(ctx context.Context, in InsertTicketArgs) (Ticket, error) {
	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}
	fields := in.CustomFields
	if len(fields) == 0 {
		fields = json.RawMessage(`{}`)
	}
	row := r.Q.QueryRow(ctx, `
		INSERT INTO tickets (tenant_id, ticket_type_id, number, status, title, description,
		                     impact, urgency, priority, category, subcategory, tags,
		                     custom_fields, requester_id, assignee_id, opened_by, source, due_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		RETURNING id`,
		in.TenantID, in.TicketTypeID, in.Number, in.Status, in.Title, in.Description,
		in.Impact, in.Urgency, in.Priority, in.Category, in.Subcategory, tags,
		fields, in.RequesterID, in.AssigneeID, in.OpenedBy, in.Source, in.DueAt)
	var id string
	if err := row.Scan(&id); err != nil {
		if db.IsUnique(err) {
			return Ticket{}, ErrNumberConflict
		}
		return Ticket{}, err
	}
	// The requester and assignee always follow their own ticket: that is what makes
	// "my tickets" and notification fan-out a single join.
	watch := make([]string, 0, len(in.Participants)+2)
	if in.RequesterID != nil && *in.RequesterID != "" {
		watch = append(watch, *in.RequesterID)
	}
	if in.AssigneeID != nil && *in.AssigneeID != "" {
		watch = append(watch, *in.AssigneeID)
	}
	watch = append(watch, in.Participants...)
	for _, uid := range dedupeStrings(watch) {
		role := "participant"
		if in.RequesterID != nil && uid == *in.RequesterID {
			role = "requester"
		}
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
			VALUES ($1, $2, $3::uuid, $4)
			ON CONFLICT (ticket_id, user_id) DO NOTHING`, in.TenantID, id, uid, role); err != nil {
			return Ticket{}, err
		}
	}
	return r.GetTicket(ctx, in.TenantID, id, "")
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// PriorityMatrix returns tenants.settings->'priority_matrix' (may be empty).
func (r *Tickets) PriorityMatrix(ctx context.Context, tenantID string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := r.Q.QueryRow(ctx,
		`SELECT coalesce(settings->'priority_matrix', 'null'::jsonb) FROM tenants WHERE id = $1`, tenantID).
		Scan(&raw)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("tickets: unknown tenant")
	}
	return raw, err
}

// UserIDInTenant checks a user is an active member of the tenant, returning their name
// for the API. Used to validate requester/assignee ids before writing them.
func (r *Tickets) UserIDInTenant(ctx context.Context, tenantID, userID string) (string, error) {
	var name string
	err := r.Q.QueryRow(ctx, `
		SELECT u.display_name
		FROM users u JOIN memberships m ON m.user_id = u.id AND m.is_active
		WHERE m.tenant_id = $1 AND u.id::text = $2 AND u.is_active`, tenantID, userID).Scan(&name)
	if db.IsNotFound(err) {
		return "", fmt.Errorf("tickets: user %s is not an active member of this tenant", userID)
	}
	return name, err
}

// updateableColumns guards the dynamic UPDATE builder: only these columns can ever be
// named, so a bug upstream cannot turn into SQL injection.
var updateableColumns = map[string]bool{
	"status": true, "title": true, "description": true, "impact": true, "urgency": true,
	"priority": true, "category": true, "subcategory": true, "tags": true,
	"custom_fields": true, "requester_id": true, "assignee_id": true, "due_at": true,
	"first_response_at": true, "resolved_at": true, "resolved_by": true,
	"closed_at": true, "closed_by": true, "snoozed_until": true,
}

// UpdateTicket applies an already-validated patch and bumps the optimistic-lock version.
func (r *Tickets) UpdateTicket(ctx context.Context, tenantID, ticketID string, patch map[string]any) (Ticket, error) {
	var (
		sets []string
		args []any
	)
	i := 3
	for col, val := range patch {
		if !updateableColumns[col] {
			return Ticket{}, fmt.Errorf("tickets: column %q is not updateable", col)
		}
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, val)
		i++
	}
	if len(sets) == 0 {
		return r.GetTicket(ctx, tenantID, ticketID, "")
	}
	sets = append(sets, "version = version + 1")
	q := fmt.Sprintf(`
		UPDATE tickets t SET %s
		WHERE t.tenant_id = $1 AND t.id = $2`, strings.Join(sets, ", "))
	if _, err := r.Q.Exec(ctx, q, append([]any{tenantID, ticketID}, args...)...); err != nil {
		return Ticket{}, err
	}
	// Re-read through the joins so the caller gets names, not just the patch it sent.
	return r.GetTicket(ctx, tenantID, ticketID, "")
}

// DeleteTicket removes a ticket and everything hanging off it (the FKs cascade).
func (r *Tickets) DeleteTicket(ctx context.Context, tenantID, ticketID string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM tickets WHERE tenant_id = $1 AND id = $2`, tenantID, ticketID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTicketNotFound
	}
	return nil
}

// AddComment inserts a reply/work note and returns it.
func (r *Tickets) AddComment(ctx context.Context, tenantID, ticketID, authorID, body, visibility, kind, email string) (Comment, error) {
	var c Comment
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_comments (tenant_id, ticket_id, author_id, author_email, body, visibility, kind)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7)
		RETURNING id, ticket_id, author_id, author_email, body, visibility, kind, edited_at, created_at`,
		tenantID, ticketID, authorID, email, body, visibility, kind).
		Scan(&c.ID, &c.TicketID, &c.AuthorID, &c.Email, &c.Body, &c.Visibility, &c.Kind, &c.EditedAt, &c.CreatedAt)
	if err != nil {
		return c, err
	}
	c.AuthorName = r.commenterName(ctx, authorID)
	return c, nil
}

func (r *Tickets) commenterName(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}
	var name string
	_ = r.Q.QueryRow(ctx, `SELECT display_name FROM users WHERE id = $1::uuid`, userID).Scan(&name)
	return name
}

// ListComments returns the conversation. internalOnly additionally reveals work notes.
func (r *Tickets) ListComments(ctx context.Context, tenantID, ticketID string, includeInternal bool, limit int) ([]Comment, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.Q.Query(ctx, `
		SELECT c.id, c.ticket_id, c.author_id, coalesce(u.display_name, ''), coalesce(c.author_email, ''),
		       c.body, c.visibility, c.kind, c.edited_at, c.created_at
		FROM ticket_comments c
		LEFT JOIN users u ON u.id = c.author_id
		WHERE c.tenant_id = $1 AND c.ticket_id = $2 AND ($3 OR c.visibility = 'public')
		ORDER BY c.created_at, c.id
		LIMIT $4`, tenantID, ticketID, includeInternal, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Comment{}
	for rows.Next() {
		var c Comment
		if err := rows.Scan(&c.ID, &c.TicketID, &c.AuthorID, &c.AuthorName, &c.Email,
			&c.Body, &c.Visibility, &c.Kind, &c.EditedAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddActivity appends to the immutable timeline.
func (r *Tickets) AddActivity(ctx context.Context, tenantID, ticketID, actorID, actorEmail, via, action, field, oldVal, newVal string, payload json.RawMessage) error {
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_activities (tenant_id, ticket_id, actor_id, actor_email, via, action, field, old_value, new_value, payload)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10)`,
		tenantID, ticketID, actorID, actorEmail, via, action, field, oldVal, newVal, payload)
	return err
}

// ListActivities returns the timeline oldest-first.
func (r *Tickets) ListActivities(ctx context.Context, tenantID, ticketID string, limit int) ([]Activity, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := r.Q.Query(ctx, `
		SELECT a.id, a.actor_id, coalesce(u.email, ''), a.via, a.action, a.field,
		       a.old_value, a.new_value, a.payload, a.created_at
		FROM ticket_activities a
		LEFT JOIN users u ON u.id = a.actor_id
		WHERE a.tenant_id = $1 AND a.ticket_id = $2
		ORDER BY a.created_at, a.id
		LIMIT $3`, tenantID, ticketID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.ActorID, &a.ActorEmail, &a.Via, &a.Action, &a.Field,
			&a.OldValue, &a.NewValue, &a.Payload, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// TicketTypes lists the tenant's types, active first.
func (r *Tickets) TicketTypes(ctx context.Context, tenantID string, activeOnly bool) ([]TicketType, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, label, prefix, description, is_incident, default_priority, is_active, sort
		FROM ticket_types
		WHERE tenant_id = $1 AND (NOT $2 OR is_active)
		ORDER BY sort, label`, tenantID, activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []TicketType{}
	for rows.Next() {
		var t TicketType
		if err := rows.Scan(&t.ID, &t.Name, &t.Label, &t.Prefix, &t.Description,
			&t.IsIncident, &t.DefaultPriority, &t.IsActive, &t.Sort); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ResolveTicketType finds a type by name or id (either may be passed by a client).
func (r *Tickets) ResolveTicketType(ctx context.Context, tenantID, nameOrID string) (TicketType, error) {
	var t TicketType
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, label, prefix, description, is_incident, default_priority, is_active, sort
		FROM ticket_types
		WHERE tenant_id = $1 AND (name = $2 OR id::text = $2)`, tenantID, nameOrID).
		Scan(&t.ID, &t.Name, &t.Label, &t.Prefix, &t.Description,
			&t.IsIncident, &t.DefaultPriority, &t.IsActive, &t.Sort)
	if db.IsNotFound(err) {
		return t, ErrTypeNotFound
	}
	return t, err
}

// Statuses lists a type's workflow states.
func (r *Tickets) Statuses(ctx context.Context, tenantID, typeID string) ([]Status, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, label, category, is_default, is_final, sort
		FROM ticket_statuses WHERE tenant_id = $1 AND ticket_type_id = $2
		ORDER BY sort, label`, tenantID, typeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Status{}
	for rows.Next() {
		var s Status
		if err := rows.Scan(&s.ID, &s.Name, &s.Label, &s.Category, &s.IsDefault, &s.IsFinal, &s.Sort); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Status looks up one state of a type.
func (r *Tickets) Status(ctx context.Context, tenantID, typeID, name string) (Status, error) {
	var s Status
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, label, category, is_default, is_final, sort
		FROM ticket_statuses
		WHERE tenant_id = $1 AND ticket_type_id = $2 AND name = $3`, tenantID, typeID, name).
		Scan(&s.ID, &s.Name, &s.Label, &s.Category, &s.IsDefault, &s.IsFinal, &s.Sort)
	if db.IsNotFound(err) {
		return s, fmt.Errorf("tickets: status %q: %w", name, ErrTicketNotFound)
	}
	return s, err
}

// Transitions lists the workflow edges of a type.
func (r *Tickets) Transitions(ctx context.Context, tenantID, typeID string) ([]Transition, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, from_status, to_status, label, permission, required_fields,
		       conditions, comment_required, sort
		FROM ticket_transitions
		WHERE tenant_id = $1 AND ticket_type_id = $2
		ORDER BY sort, label`, tenantID, typeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Transition{}
	for rows.Next() {
		var t Transition
		if err := rows.Scan(&t.ID, &t.FromStatus, &t.ToStatus, &t.Label, &t.Permission,
			&t.RequiredFields, &t.Conditions, &t.CommentRequired, &t.Sort); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Fields lists custom fields for a type, including the tenant-wide ones.
func (r *Tickets) Fields(ctx context.Context, tenantID, typeID string) ([]FieldDef, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, key, label, kind, options, help_text, default_value,
		       required_on_create, show_in_list, is_active, sort
		FROM ticket_fields
		WHERE tenant_id = $1 AND is_active AND (ticket_type_id IS NULL OR ticket_type_id = $2)
		ORDER BY sort, label`, tenantID, typeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []FieldDef{}
	for rows.Next() {
		var f FieldDef
		if err := rows.Scan(&f.ID, &f.Key, &f.Label, &f.Kind, &f.Options, &f.HelpText,
			&f.DefaultValue, &f.RequiredOnCreate, &f.ShowInList, &f.IsActive, &f.Sort); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// inverseLinkKind is the stored row that already says the same thing.
// parent_of and child_of swap; related_to is its own inverse. duplicate_of
// and caused_by have no inverse name.
func inverseLinkKind(kind string) (string, bool) {
	switch kind {
	case "parent_of":
		return "child_of", true
	case "child_of":
		return "parent_of", true
	case "related_to":
		return "related_to", true
	default:
		return "", false
	}
}

// linkKindForViewer labels a stored link from one ticket's side. When that
// ticket is the target, parent_of and child_of swap. Every other kind,
// including duplicate_of and caused_by, is returned as stored.
func linkKindForViewer(kind string, viewerIsSource bool) string {
	if viewerIsSource {
		return kind
	}
	switch kind {
	case "parent_of":
		return "child_of"
	case "child_of":
		return "parent_of"
	default:
		return kind
	}
}

// AddLink relates two tickets. Both ends must exist in the tenant.
func (r *Tickets) AddLink(ctx context.Context, tenantID, sourceID, targetID, kind, createdBy string) error {
	if sourceID == targetID {
		return ErrLinkSelf
	}
	// A parent_of B is the same fact as B child_of A, and related_to is
	// symmetric. Inserting the swapped row would otherwise succeed (the
	// unique key is directional) and the UI would show the relationship twice.
	if inv, ok := inverseLinkKind(kind); ok {
		var exists bool
		err := r.Q.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM ticket_links
				WHERE tenant_id = $1 AND source_id = $2::uuid AND target_id = $3::uuid AND kind = $4
			)`, tenantID, targetID, sourceID, inv).Scan(&exists)
		if err != nil {
			return fmt.Errorf("tickets: inverse link: %w", err)
		}
		if exists {
			return ErrLinkExists
		}
	}
	// The exact triple re-added is a no-op (links are a set: double-clicking
	// "link" is not an error). Partial uniques (one child_of parent, one
	// duplicate_of original per ticket) still raise 23505 and surface as the
	// sentinel below; the service turns it into an honest 400. Measured
	// before: both cases answered 500.
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_links (tenant_id, source_id, target_id, kind, created_by)
		VALUES ($1, $2::uuid, $3::uuid, $4, NULLIF($5, '')::uuid)
		ON CONFLICT (tenant_id, source_id, target_id, kind) DO NOTHING`,
		tenantID, sourceID, targetID, kind, createdBy)
	if db.IsUnique(err) {
		return ErrLinkExists
	}
	return err
}

// removeLinkSQL compares id as text. A junk path value must be not-found,
// matching attachments; casting $2::uuid raises 22P02 and the handler 500s.
const removeLinkSQL = `DELETE FROM ticket_links
	WHERE tenant_id = $1 AND id::text = $2
	RETURNING source_id::text, target_id::text, kind`

// RemoveLink deletes one relationship and returns its ends so the caller can
// write an outbox event in the same transaction.
func (r *Tickets) RemoveLink(ctx context.Context, tenantID, linkID string) (sourceID, targetID, kind string, err error) {
	err = r.Q.QueryRow(ctx, removeLinkSQL, tenantID, linkID).Scan(&sourceID, &targetID, &kind)
	if db.IsNotFound(err) {
		return "", "", "", ErrTicketNotFound
	}
	return sourceID, targetID, kind, err
}

// ListLinks returns both directions for a ticket, labelled from its point of
// view: the other ticket's number, title and status, and parent_of/child_of
// flipped when this ticket is the stored target.
func (r *Tickets) ListLinks(ctx context.Context, tenantID, ticketID string) ([]Link, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT l.id, l.source_id::text, l.target_id::text, l.kind,
		       CASE WHEN l.source_id::text = $2 THEN o.number ELSE i.number END,
		       CASE WHEN l.source_id::text = $2 THEN o.title  ELSE i.title  END,
		       CASE WHEN l.source_id::text = $2 THEN o.status ELSE i.status END
		FROM ticket_links l
		JOIN tickets i ON i.id = l.source_id
		JOIN tickets o ON o.id = l.target_id
		WHERE l.tenant_id = $1 AND (l.source_id::text = $2 OR l.target_id::text = $2)
		ORDER BY l.created_at`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Link{}
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.ID, &l.SourceID, &l.TargetID, &l.Kind,
			&l.TargetNumber, &l.TargetTitle, &l.TargetStatus); err != nil {
			return nil, err
		}
		l.Kind = linkKindForViewer(l.Kind, strings.EqualFold(l.SourceID, ticketID))
		out = append(out, l)
	}
	return out, rows.Err()
}

// WatchTicket adds (or refreshes) a watcher.
func (r *Tickets) WatchTicket(ctx context.Context, tenantID, ticketID, userID string) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
		VALUES ($1, $2, $3::uuid, 'watcher')
		ON CONFLICT (ticket_id, user_id) DO NOTHING`, tenantID, ticketID, userID)
	return err
}

// AddTicketParticipant ensures a requester or assignee introduced by an update
// remains visible through own-only reads.
func (r *Tickets) AddTicketParticipant(ctx context.Context, tenantID, ticketID, userID, role string) error {
	if role != "requester" {
		role = "participant"
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
		VALUES ($1, $2, $3::uuid, $4)
		ON CONFLICT (ticket_id, user_id) DO UPDATE SET
		    role = CASE
		        WHEN ticket_participants.role = 'requester' THEN ticket_participants.role
		        ELSE EXCLUDED.role
		    END`, tenantID, ticketID, userID, role)
	return err
}

// IsTicketParticipant reports whether userID follows ticketID in any role.
func (r *Tickets) IsTicketParticipant(ctx context.Context, tenantID, ticketID, userID string) (bool, error) {
	var ok bool
	err := r.Q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM ticket_participants
			WHERE tenant_id = $1 AND ticket_id = $2::uuid AND user_id = $3::uuid
		)`, tenantID, ticketID, userID).Scan(&ok)
	return ok, err
}

// UnwatchTicket removes a watcher (never the requester, who is kept for ownership).
func (r *Tickets) UnwatchTicket(ctx context.Context, tenantID, ticketID, userID string) error {
	_, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_participants
		WHERE tenant_id = $1 AND ticket_id = $2 AND user_id = $3::uuid AND role <> 'requester'`,
		tenantID, ticketID, userID)
	return err
}

// Participant is someone who follows a ticket.
type Participant struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

// ListParticipants returns who follows a ticket.
func (r *Tickets) ListParticipants(ctx context.Context, tenantID, ticketID string) ([]Participant, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT p.user_id::text, u.email, u.display_name, p.role
		FROM ticket_participants p JOIN users u ON u.id = p.user_id
		WHERE p.tenant_id = $1 AND p.ticket_id = $2
		ORDER BY p.role, u.display_name`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Participant{}
	for rows.Next() {
		var p Participant
		if err := rows.Scan(&p.UserID, &p.Email, &p.Name, &p.Role); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InsertAttachment records uploaded bytes.
func (r *Tickets) InsertAttachment(ctx context.Context, a Attachment, tenantID, ticketID, uploadedBy string) (Attachment, error) {
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_attachments (tenant_id, ticket_id, file_name, content_type, size_bytes, sha256, storage_key, uploaded_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid)
		RETURNING id, created_at`,
		tenantID, ticketID, a.FileName, a.ContentType, a.SizeBytes, a.SHA256, a.StorageKey, uploadedBy).
		Scan(&a.ID, &a.CreatedAt)
	a.TicketID = ticketID
	a.UploadedBy = nil
	if uploadedBy != "" {
		copied := uploadedBy
		a.UploadedBy = &copied
	}
	return a, err
}

// ListAttachments returns the files on a ticket.
func (r *Tickets) ListAttachments(ctx context.Context, tenantID, ticketID string) ([]Attachment, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, ticket_id, file_name, content_type, size_bytes, sha256, storage_key, uploaded_by, created_at
		FROM ticket_attachments WHERE tenant_id = $1 AND ticket_id = $2 ORDER BY created_at`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Attachment{}
	for rows.Next() {
		var a Attachment
		if err := rows.Scan(&a.ID, &a.TicketID, &a.FileName, &a.ContentType, &a.SizeBytes,
			&a.SHA256, &a.StorageKey, &a.UploadedBy, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Attachment loads one attachment's metadata inside a tenant. ::text compare
// (not $2::uuid) so a junk path id reads as not-found, not as SQLSTATE 22P02.
func (r *Tickets) Attachment(ctx context.Context, tenantID, id string) (Attachment, error) {
	var a Attachment
	err := r.Q.QueryRow(ctx, `
		SELECT id, ticket_id, file_name, content_type, size_bytes, sha256, storage_key, uploaded_by, created_at
		FROM ticket_attachments WHERE tenant_id = $1 AND id::text = $2`, tenantID, id).
		Scan(&a.ID, &a.TicketID, &a.FileName, &a.ContentType, &a.SizeBytes,
			&a.SHA256, &a.StorageKey, &a.UploadedBy, &a.CreatedAt)
	if db.IsNotFound(err) {
		return a, ErrAttachmentAbsent
	}
	return a, err
}

// DeleteAttachment removes the metadata row (bytes are swept by the worker).
func (r *Tickets) DeleteAttachment(ctx context.Context, tenantID, id string) (Attachment, error) {
	var a Attachment
	err := r.Q.QueryRow(ctx, `
		DELETE FROM ticket_attachments WHERE tenant_id = $1 AND id::text = $2
		RETURNING id, ticket_id, storage_key`, tenantID, id).
		Scan(&a.ID, &a.TicketID, &a.StorageKey)
	if db.IsNotFound(err) {
		return a, ErrAttachmentAbsent
	}
	return a, err
}

// AppendOutbox writes an event inside the caller's transaction.
func (r *Tickets) AppendOutbox(ctx context.Context, ev OutboxEvent) error {
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	}
	if len(ev.Headers) == 0 {
		ev.Headers = json.RawMessage(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		ev.TenantID, ev.AggregateType, ev.AggregateID, ev.EventType, ev.Payload, ev.Headers)
	return err
}

// TicketFilter is the compiled form of the list/search filter DSL. Empty fields mean
// "do not constrain". The service owns the parsing and the rules; this owns SQL.
type TicketFilter struct {
	TenantID   string
	Text       string
	Queue      string // queue name
	Group      string // group name
	InboxFor   string // user id: work in my groups' queues or assigned to me
	Statuses   []string
	Priorities []string
	Urgencies  []string
	Types      []string
	Categories []string
	Tags       []string

	AssigneeID   string // exact user
	AssigneeNone bool   // unassigned only
	RequesterID  string
	// ParticipantID restricts to tickets the user opened or follows. The ticket service
	// sets it for requesters, which is what keeps a requester out of other people's rows.
	ParticipantID string
	// IncludeInternal allows full-text search to match internal work notes.
	// Set by the service only when the caller holds tickets:assign.
	IncludeInternal bool
	// RestrictedViewerID hides tickets in queues marked restricted=true unless the viewer
	// is a member of the queue's owning group. Empty means the caller has routing:manage
	// and sees restricted queues.
	RestrictedViewerID string

	OpenOnly      bool
	CreatedAfter  *time.Time
	CreatedBefore *time.Time
	UpdatedAfter  *time.Time
	UpdatedBefore *time.Time

	Sort string // created_at | updated_at | number | priority | title | sla_due
	Desc bool

	// Cursor is the last (sort value, id) of the previous page, keyset style.
	CursorValue string
	CursorID    string

	Limit int
}

// sortExpr maps the public sort names onto SQL, with priority ordered by meaning rather
// than alphabet. Anything unknown falls back to created_at so a typo cannot reach SQL.
// WithAssignee narrows a filter to one assignee.
func (f TicketFilter) WithAssignee(userID string) TicketFilter {
	f.AssigneeID, f.AssigneeNone = userID, false
	f.ParticipantID = ""
	return f
}

// WithRequester narrows a filter to one requester.
func (f TicketFilter) WithRequester(userID string) TicketFilter {
	f.RequesterID, f.ParticipantID = userID, ""
	return f
}

// WithUnassigned narrows a filter to the unassigned pile.
func (f TicketFilter) WithUnassigned() TicketFilter {
	f.AssigneeNone, f.ParticipantID = true, ""
	return f
}

// priorityRankCase orders priority by severity. The cursor stores the name
// ("critical"); both sides of a keyset comparison must use this CASE or
// Postgres rejects integer > text.
const priorityRankCase = `CASE %s WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END`
const slaDueSortExpr = `COALESCE((SELECT min(s.due_at) FROM sla_timers s WHERE s.ticket_id = t.id AND s.state IN ('running','paused')), '9999-12-31T23:59:59Z'::timestamptz)`

func sortExpr(sort string) string {
	switch sort {
	case "updated_at":
		return "t.updated_at"
	case "number":
		return "t.number"
	case "title":
		return "lower(t.title)"
	case "priority":
		return fmt.Sprintf(priorityRankCase, "t.priority")
	case "sla_due":
		return slaDueSortExpr
	case "created_at", "":
		return "t.created_at"
	default:
		return "t.created_at"
	}
}

// cursorPredicate is the keyset comparison. Priority compares the numeric CASE
// of the column to the same CASE of the cursor name; other sorts keep a typed
// cast of the stored cursor value.
func cursorPredicate(sort string, desc bool, valueIdx, idIdx int) string {
	op := ">"
	if desc {
		op = "<"
	}
	right := fmt.Sprintf("$%d::text", valueIdx)
	if sort == "priority" {
		right = fmt.Sprintf(priorityRankCase, fmt.Sprintf("$%d", valueIdx))
	} else if sortIsTime(sort) {
		right = fmt.Sprintf("$%d::timestamptz", valueIdx)
	}
	return fmt.Sprintf("(%s, t.id) %s (%s, $%d::uuid)", sortExpr(sort), op, right, idIdx)
}

func sortIsTime(sort string) bool {
	return sort == "created_at" || sort == "updated_at" || sort == "sla_due" || sort == ""
}

// SearchTickets runs the filter and returns one page plus the keyset values to continue
// from (empty when the last page was returned).
func (r *Tickets) SearchTickets(ctx context.Context, f TicketFilter) ([]Ticket, string, string, error) {
	var (
		wh []string
		an []any
	)
	an = append(an, f.TenantID)
	wh = append(wh, fmt.Sprintf("t.tenant_id = $%d", len(an)))

	inList := func(col string, vals []string) {
		if len(vals) == 0 {
			return
		}
		ph := make([]string, 0, len(vals))
		for _, v := range vals {
			an = append(an, v)
			ph = append(ph, fmt.Sprintf("$%d", len(an)))
		}
		wh = append(wh, fmt.Sprintf("%s IN (%s)", col, strings.Join(ph, ", ")))
	}

	inList("st.name", f.Statuses)
	inList("t.priority", f.Priorities)
	inList("t.urgency", f.Urgencies)
	inList("ty.name", f.Types)
	inList("t.category", f.Categories)
	if len(f.Tags) > 0 {
		an = append(an, f.Tags)
		wh = append(wh, fmt.Sprintf("t.tags && $%d::text[]", len(an)))
	}
	if f.AssigneeID != "" {
		an = append(an, f.AssigneeID)
		wh = append(wh, fmt.Sprintf("t.assignee_id = $%d::uuid", len(an)))
	}
	if f.AssigneeNone {
		wh = append(wh, "t.assignee_id IS NULL")
	}
	if f.RequesterID != "" {
		an = append(an, f.RequesterID)
		wh = append(wh, fmt.Sprintf("t.requester_id = $%d::uuid", len(an)))
	}
	if f.ParticipantID != "" {
		an = append(an, f.ParticipantID)
		wh = append(wh, fmt.Sprintf(`(t.requester_id = $%d::uuid OR EXISTS (
			SELECT 1 FROM ticket_participants p WHERE p.ticket_id = t.id AND p.user_id = $%d::uuid))`,
			len(an), len(an)))
	}
	if strings.TrimSpace(f.RestrictedViewerID) != "" {
		an = append(an, f.RestrictedViewerID)
		wh = append(wh, fmt.Sprintf(`(q.id IS NULL OR NOT q.restricted OR EXISTS (
			SELECT 1
			FROM queues q2
			JOIN group_members gm ON gm.group_id = q2.group_id AND gm.tenant_id = q2.tenant_id
			WHERE q2.id = t.queue_id AND q2.tenant_id = t.tenant_id
			  AND gm.user_id = $%d::uuid))`, len(an)))
	}
	if strings.TrimSpace(f.Queue) != "" {
		an = append(an, f.Queue)
		wh = append(wh, fmt.Sprintf(`EXISTS (SELECT 1 FROM queues qf WHERE qf.id = t.queue_id AND qf.name = $%d)`, len(an)))
	}
	if strings.TrimSpace(f.Group) != "" {
		an = append(an, f.Group)
		wh = append(wh, fmt.Sprintf(`EXISTS (SELECT 1 FROM groups gf WHERE gf.id = t.group_id AND gf.name = $%d)`, len(an)))
	}
	if strings.TrimSpace(f.InboxFor) != "" {
		an = append(an, f.InboxFor)
		wh = append(wh, fmt.Sprintf(`(t.assignee_id = $%d::uuid OR EXISTS (
		    SELECT 1 FROM queues qi JOIN group_members gm ON gm.group_id = qi.group_id
		    WHERE qi.id = t.queue_id AND gm.user_id = $%d::uuid))`, len(an), len(an)))
	}
	if f.OpenOnly {
		wh = append(wh, `st.category IN ('open', 'pending')`)
	}
	for _, rng := range []struct {
		col    string
		after  *time.Time
		before *time.Time
	}{
		{"t.created_at", f.CreatedAfter, f.CreatedBefore},
		{"t.updated_at", f.UpdatedAfter, f.UpdatedBefore},
	} {
		if rng.after != nil {
			an = append(an, *rng.after)
			wh = append(wh, fmt.Sprintf("%s >= $%d", rng.col, len(an)))
		}
		if rng.before != nil {
			an = append(an, *rng.before)
			wh = append(wh, fmt.Sprintf("%s < $%d", rng.col, len(an)))
		}
	}
	if strings.TrimSpace(f.Text) != "" {
		an = append(an, f.Text)
		// websearch_to_tsquery tolerates junk input (stray quotes or operators) instead
		// of erroring, which matters because this string comes straight from a browser.
		// Internal work-note vectors are included only when the caller is staff.
		// OR the @@ predicates so each GIN index can be used. Concatenating the
		// vectors does not match tickets_search_idx or the per-vector indexes.
		n := len(an)
		clause := fmt.Sprintf(`(t.search_vector @@ websearch_to_tsquery('simple', $%d) OR t.comment_vector @@ websearch_to_tsquery('simple', $%d))`, n, n)
		if f.IncludeInternal {
			clause = fmt.Sprintf(`(t.search_vector @@ websearch_to_tsquery('simple', $%d) OR t.comment_vector @@ websearch_to_tsquery('simple', $%d) OR t.internal_comment_vector @@ websearch_to_tsquery('simple', $%d))`, n, n, n)
		}
		wh = append(wh, clause)
	}

	if f.CursorValue != "" && f.CursorID != "" {
		an = append(an, f.CursorValue, f.CursorID)
		wh = append(wh, cursorPredicate(f.Sort, f.Desc, len(an)-1, len(an)))
	}

	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 25
	}
	dir := "ASC"
	if f.Desc {
		dir = "DESC"
	}
	q := fmt.Sprintf(`SELECT %s %s WHERE %s ORDER BY %s %s, t.id %s LIMIT %d`,
		ticketColumns, ticketFrom, strings.Join(wh, " AND "),
		sortExpr(f.Sort), dir, dir, limit+1)

	rows, err := r.Q.Query(ctx, q, an...)
	if err != nil {
		return nil, "", "", err
	}
	defer rows.Close()

	out := []Ticket{}
	for rows.Next() {
		t, err := r.scanTicket(rows)
		if err != nil {
			return nil, "", "", err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, "", "", err
	}

	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	nextValue, nextID := "", ""
	if hasMore && len(out) > 0 {
		last := out[len(out)-1]
		nextID = last.ID
		if sortIsTime(f.Sort) || f.Sort == "" {
			switch f.Sort {
			case "updated_at":
				nextValue = last.UpdatedAt.UTC().Format(time.RFC3339Nano)
			case "sla_due":
				var due time.Time
				_ = r.Q.QueryRow(ctx, `SELECT `+slaDueSortExpr+` FROM tickets t WHERE t.id = $1::uuid`, last.ID).Scan(&due)
				if due.IsZero() {
					due = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
				}
				nextValue = due.UTC().Format(time.RFC3339Nano)
			default:
				nextValue = last.CreatedAt.UTC().Format(time.RFC3339Nano)
			}
		} else {
			switch f.Sort {
			case "priority":
				nextValue = last.Priority
			case "number":
				nextValue = last.Number
			case "title":
				nextValue = strings.ToLower(last.Title)
			}
		}
	}
	return out, nextValue, nextID, nil
}

// CountTickets reports the total behind a filter (used for saved-view summaries).
func (r *Tickets) CountOpenFor(ctx context.Context, tenantID, userID string) (int64, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		SELECT count(*)
		FROM tickets t JOIN ticket_statuses st
		  ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		WHERE t.tenant_id = $1 AND st.category IN ('open', 'pending')
		  AND (t.assignee_id = $2::uuid OR t.requester_id = $2::uuid)`, tenantID, userID).Scan(&n)
	return n, err
}

// NextScheduledTicketIDs pages tickets that scheduled automations may still
// touch (open, pending, resolved), in id order. afterID is the last id of the
// previous page; empty starts at the beginning. The empty-cursor guard uses
// CASE so Postgres does not cast ” to uuid.
func (r *Tickets) NextScheduledTicketIDs(ctx context.Context, tenantID, afterID string, limit int) ([]string, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := r.Q.Query(ctx, `
		SELECT tk.id::text
		FROM tickets tk
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE tk.tenant_id = $1
		  AND ts.category IN ('open', 'pending', 'resolved')
		  AND CASE WHEN $2 = '' THEN true ELSE tk.id > $2::uuid END
		ORDER BY tk.id
		LIMIT $3`, tenantID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OutboxStats is a cheap peek for /api/v1/stats and the smoke test.
func (r *Tickets) OutboxStats(ctx context.Context) (pending int64, lastType string, err error) {
	if err = r.Q.QueryRow(ctx, `
		SELECT count(*) FROM outbox_events WHERE processed_at IS NULL`).Scan(&pending); err != nil {
		return 0, "", err
	}
	err = r.Q.QueryRow(ctx, `
		SELECT coalesce((SELECT event_type FROM outbox_events ORDER BY created_at DESC LIMIT 1), '')
	`).Scan(&lastType)
	return pending, lastType, err
}

// MergeTicketTransfers moves participants/watchers, attachments, CI links, and
// cancels active SLA timers from sourceID into targetID inside the caller's tx.
func (r *Tickets) MergeTicketTransfers(ctx context.Context, tenantID, sourceID, targetID, closedStatus, actorID string, now time.Time) error {
	// 1. Copy all participants (including requester) onto target as watchers.
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
		SELECT tenant_id, $3::uuid, user_id, CASE WHEN role = 'requester' THEN 'watcher' ELSE role END
		FROM ticket_participants
		WHERE tenant_id = $1 AND ticket_id = $2::uuid
		ON CONFLICT (ticket_id, user_id) DO NOTHING`, tenantID, sourceID, targetID); err != nil {
		return err
	}
	// 2. Move attachments onto target so evidence is visible in one place and downloadable.
	if _, err := r.Q.Exec(ctx, `
		UPDATE ticket_attachments
		SET ticket_id = $3::uuid
		WHERE tenant_id = $1 AND ticket_id = $2::uuid`, tenantID, sourceID, targetID); err != nil {
		return err
	}
	// 3. Copy affected CIs onto target.
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_ci_links (tenant_id, ticket_id, ci_id)
		SELECT tenant_id, $3::uuid, ci_id
		FROM ticket_ci_links
		WHERE tenant_id = $1 AND ticket_id = $2::uuid
		ON CONFLICT (ticket_id, ci_id) DO NOTHING`, tenantID, sourceID, targetID); err != nil {
		return err
	}
	// 4. Record duplicate_of link (remove any previous duplicate_of on source first).
	if _, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_links
		WHERE tenant_id = $1 AND source_id = $2::uuid AND kind = 'duplicate_of'`, tenantID, sourceID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_links (tenant_id, source_id, target_id, kind, created_by)
		VALUES ($1, $2::uuid, $3::uuid, 'duplicate_of', NULLIF($4, '')::uuid)
		ON CONFLICT DO NOTHING`, tenantID, sourceID, targetID, actorID); err != nil {
		return err
	}
	// 5. Cancel running/paused SLA timers on the duplicate ticket.
	if _, err := r.Q.Exec(ctx, `
		UPDATE sla_timers
		SET state = 'cancelled', completed_at = $3, updated_at = $3
		WHERE tenant_id = $1 AND ticket_id = $2::uuid AND state IN ('running', 'paused')`,
		tenantID, sourceID, now); err != nil {
		return err
	}
	// 6. Close source ticket and stamp merged_into_id.
	var actorUUID any
	if actorID != "" {
		actorUUID = actorID
	}
	_, err := r.Q.Exec(ctx, `
		UPDATE tickets
		SET status = $3,
		    merged_into_id = $4::uuid,
		    resolved_at = COALESCE(resolved_at, $5),
		    resolved_by = COALESCE(resolved_by, $6::uuid),
		    closed_at = $5,
		    closed_by = $6::uuid,
		    version = version + 1,
		    updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2::uuid`,
		tenantID, sourceID, closedStatus, targetID, now, actorUUID)
	return err
}

// LatestCommentID returns the id of the newest comment on a ticket (or "" when none).
func (r *Tickets) LatestCommentID(ctx context.Context, tenantID, ticketID string, includeInternal bool) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM ticket_comments
		WHERE tenant_id = $1 AND ticket_id = $2::uuid AND ($3 OR visibility = 'public')
		ORDER BY created_at DESC, id DESC LIMIT 1`, tenantID, ticketID, includeInternal).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil
	}
	return id, err
}
