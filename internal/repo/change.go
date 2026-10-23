package repo

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Typed misses for the change/approval domain.
var (
	ErrChangeNotFound   = errors.New("change: not found")
	ErrChangeConflict   = errors.New("change: state conflict") // stale from-state; service maps this to change.ErrState
	ErrModelNotFound    = errors.New("change: model not found")
	ErrReleaseNotFound  = errors.New("change: release not found")
	ErrApprovalNotFound = errors.New("approval: request not found")
	ErrStepNotFound     = errors.New("approval: step not found")
	ErrNotCandidate     = errors.New("approval: actor is not a candidate for the active step")
	ErrFreezeNotFound   = errors.New("change: freeze window not found")
)

// Raw is an inline SQL value for UpdateChange sets (e.g. "clock_timestamp()")
// instead of a bound parameter — stamp columns must use the database clock.
type Raw string

// ChangeRoutes is the SQL half of change management + approvals.
type ChangeRoutes struct {
	Q db.Querier
}

// NewChange wraps a pool or tx.
func NewChange(q db.Querier) *ChangeRoutes { return &ChangeRoutes{Q: q} }

// TenantCursor is one tenant in created_at, id order for keyset paging.
type TenantCursor struct {
	ID        string
	CreatedAt time.Time
}

// ListTenantIDs pages tenants by (created_at, id). An empty afterID starts
// at the beginning. The comparison sits in CASE so a NULL cursor does not
// cast an unused parameter.
func (r *ChangeRoutes) ListTenantIDs(ctx context.Context, after time.Time, afterID string, limit int) ([]TenantCursor, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var cursorID any
	var cursorAt any
	if afterID != "" {
		cursorID = afterID
		cursorAt = after
	}
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, created_at FROM tenants
		WHERE CASE
			WHEN $1::uuid IS NULL THEN true
			ELSE (created_at, id) > ($2::timestamptz, $1::uuid)
		END
		ORDER BY created_at, id
		LIMIT $3`, cursorID, cursorAt, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantCursor
	for rows.Next() {
		var t TenantCursor
		if err := rows.Scan(&t.ID, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CIServiceOwner returns the CI's owner, or the business service owner when
// the CI itself has none. A missing CI yields an empty string.
func (r *ChangeRoutes) CIServiceOwner(ctx context.Context, tenantID, ciID string) (string, error) {
	var owner string
	err := r.Q.QueryRow(ctx, `
		SELECT COALESCE(c.owner_id::text, b.owner_id::text, '')
		FROM configuration_items c
		LEFT JOIN business_services b ON b.ci_id = c.id AND b.tenant_id = c.tenant_id
		WHERE c.id = $2::uuid AND c.tenant_id = $1::uuid`, tenantID, ciID).Scan(&owner)
	if db.IsNotFound(err) {
		return "", nil
	}
	return owner, err
}

// ApprovalSubject loads the request's change id (when the entity is a change),
// that change's number, and the request subject.
func (r *ChangeRoutes) ApprovalSubject(ctx context.Context, requestID string) (changeID, number, subject string, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT CASE WHEN a.entity_type = 'change' THEN a.entity_id::text ELSE '' END,
		       CASE WHEN a.entity_type = 'change' THEN COALESCE(c.number::text, '') ELSE '' END,
		       COALESCE(a.subject, '')
		FROM approval_requests a
		LEFT JOIN changes c ON c.id = a.entity_id AND a.entity_type = 'change'
		WHERE a.id = $1::uuid`, requestID).Scan(&changeID, &number, &subject)
	if db.IsNotFound(err) {
		return "", "", "", nil
	}
	return changeID, number, subject, err
}

// InsertOutbox writes one event inside the caller's transaction.
func (r *ChangeRoutes) InsertOutbox(ctx context.Context, tenantID, aggregateType, aggregateID, eventType string, payload []byte) error {
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1, $2, $3, $4, $5::jsonb, '{}'::jsonb)`,
		tenantID, aggregateType, aggregateID, eventType, payload)
	return err
}

// --- changes --------------------------------------------------------------------

type Change struct {
	ID            string          `json:"id"`
	Number        string          `json:"number"`
	ShortDesc     string          `json:"short_description"`
	Description   string          `json:"description,omitempty"`
	Kind          string          `json:"kind"`
	State         string          `json:"state"`
	Risk          string          `json:"risk"`
	Impact        string          `json:"impact"`
	CIID          string          `json:"ci_id,omitempty"`
	CIName        string          `json:"ci_name,omitempty"`
	ModelID       string          `json:"model_id,omitempty"`
	ModelName     string          `json:"model_name,omitempty"`
	ReleaseID     string          `json:"release_id,omitempty"`
	ReleaseName   string          `json:"release_name,omitempty"`
	OwnerID       *string         `json:"owner_id,omitempty"`
	OwnerName     string          `json:"owner_name,omitempty"`
	SchedStart    *time.Time      `json:"scheduled_start,omitempty"`
	SchedEnd      *time.Time      `json:"scheduled_end,omitempty"`
	ImplPlan      string          `json:"implementation_plan,omitempty"`
	BackoutPlan   string          `json:"backout_plan,omitempty"`
	Tasks         json.RawMessage `json:"tasks"`
	VerifyNotes   string          `json:"verify_notes,omitempty"`
	ReviewNotes   string          `json:"review_notes,omitempty"`
	Conflicts     json.RawMessage `json:"conflict_report"`
	CloseReason   string          `json:"close_reason,omitempty"`
	SubmittedAt   *time.Time      `json:"submitted_at,omitempty"`
	ImplementedAt *time.Time      `json:"implemented_at,omitempty"`
	ClosedAt      *time.Time      `json:"closed_at,omitempty"`
	CreatedByName string          `json:"created_by_name,omitempty"`
	CreatedBy     string          `json:"-"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

const chgCols = `c.id, c.number, c.short_description, c.description, c.kind, c.state,
	c.risk, c.impact, COALESCE(c.ci_id::text, ''), COALESCE(ci.name, ''),
	COALESCE(c.model_id::text, ''), COALESCE(m.name, ''), COALESCE(c.release_id::text, ''),
	COALESCE(rel.name, ''), c.owner_id, COALESCE(u.display_name, ''), c.scheduled_start,
	c.scheduled_end, c.implementation_plan, c.backout_plan, c.tasks, c.verify_notes,
	c.review_notes, c.conflict_report, c.close_reason, c.submitted_at, c.implemented_at,
	c.closed_at, COALESCE(cb.display_name, ''), COALESCE(c.created_by::text, ''), c.created_at, c.updated_at`

const chgFrom = ` FROM changes c
	LEFT JOIN configuration_items ci ON ci.id = c.ci_id
	LEFT JOIN change_models m ON m.id = c.model_id
	LEFT JOIN releases rel ON rel.id = c.release_id
	LEFT JOIN users u ON u.id = c.owner_id
	LEFT JOIN users cb ON cb.id = c.created_by`

func scanChange(scan func(dest ...any) error) (Change, error) {
	var c Change
	err := scan(&c.ID, &c.Number, &c.ShortDesc, &c.Description, &c.Kind, &c.State,
		&c.Risk, &c.Impact, &c.CIID, &c.CIName, &c.ModelID, &c.ModelName,
		&c.ReleaseID, &c.ReleaseName, &c.OwnerID, &c.OwnerName, &c.SchedStart,
		&c.SchedEnd, &c.ImplPlan, &c.BackoutPlan, &c.Tasks, &c.VerifyNotes,
		&c.ReviewNotes, &c.Conflicts, &c.CloseReason, &c.SubmittedAt, &c.ImplementedAt,
		&c.ClosedAt, &c.CreatedByName, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

func (r *ChangeRoutes) NextChangeNumber(ctx context.Context, tenantID string) (string, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		INSERT INTO change_counters (tenant_id, last_value) VALUES ($1, 1001)
		ON CONFLICT (tenant_id) DO UPDATE SET last_value = change_counters.last_value + 1
		RETURNING last_value`, tenantID).Scan(&n)
	if err != nil {
		return "", err
	}
	return "CHG-" + itoa64(n), nil
}

type ChangeInput struct {
	ShortDesc   string
	Description string
	Kind        string
	Risk        string
	Impact      string
	CIID        string
	ModelID     string
	ReleaseID   string
	OwnerID     string
	SchedStart  *time.Time
	SchedEnd    *time.Time
	ImplPlan    string
	BackoutPlan string
	Tasks       json.RawMessage
	CIs         []string
	CreatedBy   string
}

func (r *ChangeRoutes) CreateChange(ctx context.Context, tenantID string, in ChangeInput) (string, string, error) {
	number, err := r.NextChangeNumber(ctx, tenantID)
	if err != nil {
		return "", "", err
	}
	if len(in.Tasks) == 0 {
		in.Tasks = json.RawMessage(`[]`)
	}
	var id string
	err = r.Q.QueryRow(ctx, `
		INSERT INTO changes (tenant_id, number, short_description, description, kind, risk, impact,
			ci_id, model_id, release_id, owner_id, scheduled_start, scheduled_end,
			implementation_plan, backout_plan, tasks, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,'')::uuid,NULLIF($9,'')::uuid,NULLIF($10,'')::uuid,
			NULLIF($11,'')::uuid,$12,$13,$14,$15,$16,NULLIF($17,'')::uuid)
		RETURNING id`,
		tenantID, number, in.ShortDesc, in.Description, in.Kind, in.Risk, in.Impact,
		in.CIID, in.ModelID, in.ReleaseID, in.OwnerID, in.SchedStart, in.SchedEnd,
		in.ImplPlan, in.BackoutPlan, in.Tasks, in.CreatedBy).Scan(&id)
	if err != nil {
		return "", "", err
	}
	for _, ci := range in.CIs {
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO change_ci_links (tenant_id, change_id, ci_id)
			VALUES ($1, $2::uuid, $3::uuid) ON CONFLICT DO NOTHING`, tenantID, id, ci); err != nil {
			return id, number, err
		}
	}
	return id, number, nil
}

// GetChange resolves by id or number.
// LockChange pins the change row (inside a transaction) so concurrent writers
// serialize before they read state. Decide, Transition, Submit, and Update all
// take it.
//
// Measured unprotected, two ways:
//   - a racing approve||reject both returned 200 and the loser silently
//     replayed the winner's outcome without its own decision being recorded
//   - two Submits both observed "no pending request" and inserted one each,
//     and UpdateChange (matched on id alone) let a stale writer overwrite a
//     state another transaction had already moved
//
// The AND state = $from predicate on UpdateChange turns that stale write into
// ErrChangeConflict (zero rows) instead of a silent overwrite. The partial
// unique index on pending approval_requests is the backstop for the insert.
func (r *ChangeRoutes) LockChange(ctx context.Context, tenantID, ref string) error {
	_, err := r.Q.Exec(ctx, `SELECT 1 FROM changes
		WHERE tenant_id = $1 AND (id::text = $2 OR number = $2::citext) FOR UPDATE`, tenantID, ref)
	return err
}

func (r *ChangeRoutes) GetChange(ctx context.Context, tenantID, ref string) (Change, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+chgCols+chgFrom+`
		WHERE c.tenant_id = $1 AND (c.id::text = $2 OR c.number = $2::citext)`, tenantID, ref)
	c, err := scanChange(row.Scan)
	if db.IsNotFound(err) {
		return c, ErrChangeNotFound
	}
	return c, err
}

type ChangeFilter struct {
	Q       string
	State   string
	Kind    string
	Risk    string
	CI      string // ci name/id
	OwnerID string
	Release string
	Limit   int
	Offset  int
}

func (r *ChangeRoutes) SearchChanges(ctx context.Context, tenantID string, f ChangeFilter) ([]Change, int, error) {
	where := []string{"c.tenant_id = $1"}
	args := []any{tenantID}
	n := 1
	add := func(expr, arg string) {
		n++
		args = append(args, arg)
		where = append(where, cmdbReplaceN(expr, n))
	}
	if f.Q != "" {
		add(`(c.number::text ILIKE '%'||$N||'%' OR c.short_description ILIKE '%'||$N||'%')`, f.Q)
	}
	if f.State != "" {
		add("c.state = $N", f.State)
	}
	if f.Kind != "" {
		add("c.kind = $N", f.Kind)
	}
	if f.Risk != "" {
		add("c.risk = $N", f.Risk)
	}
	if f.OwnerID != "" {
		add("c.owner_id = $N::uuid", f.OwnerID)
	}
	if f.CI != "" {
		add(`(c.ci_id::text = $N OR c.id IN (
			SELECT l.change_id FROM change_ci_links l JOIN configuration_items x ON x.id = l.ci_id
			WHERE x.name = $2::citext OR x.id::text = $2))`, f.CI)
	}
	if f.Release != "" {
		add("c.release_id IN (SELECT id FROM releases WHERE tenant_id = $1 AND name = $N::citext)", f.Release)
	}
	cond := ""
	for _, w := range where {
		if cond != "" {
			cond += " AND "
		}
		cond += w
	}
	limit, offset := clampPage(f.Limit, f.Offset, 50, 200)
	var total int
	if err := r.Q.QueryRow(ctx, `SELECT count(*)`+chgFrom+` WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := r.Q.Query(ctx, `SELECT `+chgCols+chgFrom+` WHERE `+cond+
		` ORDER BY c.created_at DESC LIMIT $`+cmdbItoa(n+1)+` OFFSET $`+cmdbItoa(n+2), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		c, err := scanChange(rows.Scan)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// UpdateChange applies column sets built by the service (whitelisted keys).
// fromState is the state the caller read; the UPDATE matches it so a stale
// writer (overlapping transition or submit) affects 0 rows and returns
// ErrChangeConflict instead of overwriting the row.
func (r *ChangeRoutes) UpdateChange(ctx context.Context, tenantID, id, fromState string, sets map[string]any) (Change, error) {
	if len(sets) == 0 {
		var state string
		err := r.Q.QueryRow(ctx, `SELECT state FROM changes WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id).Scan(&state)
		if db.IsNotFound(err) {
			return Change{}, ErrChangeNotFound
		}
		if err != nil {
			return Change{}, err
		}
		if state != fromState {
			return Change{}, ErrChangeConflict
		}
		return r.GetChange(ctx, tenantID, id)
	}
	args := []any{tenantID, id, fromState}
	n := 3
	var frags []string
	for col, val := range sets {
		if raw, ok := val.(Raw); ok {
			frags = append(frags, col+" = "+string(raw))
			continue
		}
		n++
		frags = append(frags, col+" = $"+cmdbItoa(n))
		args = append(args, val)
	}
	q := `UPDATE changes SET ` + cmdbJoin(frags, ", ") + ` WHERE tenant_id = $1 AND id = $2::uuid AND state = $3`
	tag, err := r.Q.Exec(ctx, q, args...)
	if err != nil {
		return Change{}, err
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		err := r.Q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM changes WHERE tenant_id = $1 AND id = $2::uuid)`, tenantID, id).Scan(&exists)
		if err != nil {
			return Change{}, err
		}
		if !exists {
			return Change{}, ErrChangeNotFound
		}
		return Change{}, ErrChangeConflict
	}
	return r.GetChange(ctx, tenantID, id)
}

func (r *ChangeRoutes) DeleteChange(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM changes WHERE tenant_id = $1 AND id::text = $2 AND state = 'draft'`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrChangeNotFound
	}
	return nil
}

func (r *ChangeRoutes) ChangeCIs(ctx context.Context, tenantID, changeID string) ([]CI, error) {
	rows, err := r.Q.Query(ctx, `SELECT `+ciCols+ciFrom+`
		JOIN change_ci_links l ON l.ci_id = c.id
		WHERE l.tenant_id = $1 AND l.change_id = $2::uuid ORDER BY lower(c.name) LIMIT 200`, tenantID, changeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CI
	for rows.Next() {
		c, err := scanCI(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *ChangeRoutes) SetChangeCIs(ctx context.Context, tenantID, changeID string, ciIDs []string) error {
	if _, err := r.Q.Exec(ctx, `DELETE FROM change_ci_links WHERE tenant_id = $1 AND change_id = $2::uuid`,
		tenantID, changeID); err != nil {
		return err
	}
	for _, ci := range ciIDs {
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO change_ci_links (tenant_id, change_id, ci_id)
			VALUES ($1, $2::uuid, $3::uuid) ON CONFLICT DO NOTHING`, tenantID, changeID, ci); err != nil {
			return err
		}
	}
	return nil
}

// ChangeAudit -------------------------------------------------------------------

func (r *ChangeRoutes) AuditChange(ctx context.Context, tenantID, changeID, actorID, action string, detail json.RawMessage) error {
	if len(detail) == 0 {
		detail = json.RawMessage(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO change_audit (tenant_id, change_id, actor_id, action, detail)
		VALUES ($1, $2::uuid, NULLIF($3,'')::uuid, $4, $5)`, tenantID, changeID, actorID, action, detail)
	return err
}

type ChangeAuditRow struct {
	ID        string          `json:"id"`
	Action    string          `json:"action"`
	Actor     string          `json:"actor,omitempty"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt time.Time       `json:"created_at"`
}

func (r *ChangeRoutes) ChangeAudit(ctx context.Context, tenantID, changeID string) ([]ChangeAuditRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT a.id, a.action, COALESCE(u.display_name, ''), a.detail, a.created_at
		FROM change_audit a LEFT JOIN users u ON u.id = a.actor_id
		WHERE a.tenant_id = $1 AND a.change_id = $2::uuid
		ORDER BY a.created_at LIMIT 200`, tenantID, changeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChangeAuditRow
	for rows.Next() {
		var a ChangeAuditRow
		if err := rows.Scan(&a.ID, &a.Action, &a.Actor, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- approvals ---------------------------------------------------------------------

type ApprovalStep struct {
	ID           string     `json:"id"`
	RequestID    string     `json:"request_id"`
	StepNo       int        `json:"step_no"`
	Label        string     `json:"label"`
	ApproverKind string     `json:"approver_kind"`
	ApproverRef  string     `json:"approver_ref"`
	Quorum       int        `json:"quorum"`
	State        string     `json:"state"`
	DueAt        *time.Time `json:"due_at,omitempty"`
	EscalatedAt  *time.Time `json:"escalated_at,omitempty"`
	EscalateRole string     `json:"escalate_role"`
	DecidedAt    *time.Time `json:"decided_at,omitempty"`
	Note         string     `json:"decision_note,omitempty"`
	// resolved at read time for UI/MCP presentation:
	Candidates []string `json:"candidates,omitempty"` // user ids this step is waiting on (active state)
	MyTurn     bool     `json:"my_turn,omitempty"`
	Approvals  int      `json:"approvals"`
	Rejected   bool     `json:"-"`                 // one candidate already cast a veto
	Subject    string   `json:"subject,omitempty"` // joined for "my approvals"
	EntityID   string   `json:"entity_id,omitempty"`
}

type ApprovalRequest struct {
	ID          string         `json:"id"`
	EntityType  string         `json:"entity_type"`
	EntityID    string         `json:"entity_id"`
	Subject     string         `json:"subject"`
	Mode        string         `json:"mode"`
	State       string         `json:"state"`
	RequestedBy string         `json:"requested_by,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	DecidedAt   *time.Time     `json:"decided_at,omitempty"`
	Steps       []ApprovalStep `json:"steps"`
}

type StepInput struct {
	StepNo       int
	Label        string
	ApproverKind string
	ApproverRef  string
	Quorum       int
	DueMins      int
	EscalateRole string
}

func (r *ChangeRoutes) CreateApprovalRequest(ctx context.Context, tenantID, entityType, entityID, subject, mode, requestedBy string, steps []StepInput) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO approval_requests (tenant_id, entity_type, entity_id, subject, mode, requested_by)
		VALUES ($1, $2, $3::uuid, $4, $5, NULLIF($6,'')::uuid) RETURNING id`,
		tenantID, entityType, entityID, subject, cmdbOrDefault(mode, "sequential"), requestedBy).Scan(&id)
	if err != nil {
		return "", err
	}
	for i, st := range steps {
		stepNo := st.StepNo
		if stepNo == 0 {
			stepNo = i + 1
		}
		quorum := st.Quorum
		if quorum <= 0 {
			quorum = 1
		}
		state := "waiting"
		if mode == "parallel" || stepNo == 1 {
			state = "active"
		}
		var due any
		if st.DueMins > 0 {
			due = (time.Duration(st.DueMins) * time.Minute).String()
		}
		role := cmdbOrDefault(st.EscalateRole, "manager")
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO approval_steps (tenant_id, request_id, step_no, label, approver_kind,
				approver_ref, quorum, state, escalate_role, due_at)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $10,
			        CASE WHEN $9::interval IS NULL THEN NULL
			             ELSE clock_timestamp() + $9::interval END)`,
			tenantID, id, stepNo, st.Label, st.ApproverKind, st.ApproverRef, quorum, state, due, role); err != nil {
			return id, err
		}
	}
	return id, nil
}

// ActiveApprovalFor returns the open request for an entity, if any.
func (r *ChangeRoutes) ActiveApprovalFor(ctx context.Context, tenantID, entityType, entityID string) (ApprovalRequest, error) {
	var a ApprovalRequest
	err := r.Q.QueryRow(ctx, `
		SELECT id, entity_type, entity_id::text, subject, mode, state,
		       COALESCE(requested_by::text, ''), created_at, decided_at
		FROM approval_requests
		WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid AND state = 'pending'`,
		tenantID, entityType, entityID).
		Scan(&a.ID, &a.EntityType, &a.EntityID, &a.Subject, &a.Mode, &a.State,
			&a.RequestedBy, &a.CreatedAt, &a.DecidedAt)
	if db.IsNotFound(err) {
		return a, ErrApprovalNotFound
	}
	if err != nil {
		return a, err
	}
	steps, err := r.StepsFor(ctx, tenantID, a.ID)
	a.Steps = steps
	return a, err
}

// ApprovalForLatest returns the most recent request regardless of state.
func (r *ChangeRoutes) ApprovalForLatest(ctx context.Context, tenantID, entityType, entityID string) (ApprovalRequest, error) {
	var a ApprovalRequest
	err := r.Q.QueryRow(ctx, `
		SELECT id, entity_type, entity_id::text, subject, mode, state,
		       COALESCE(requested_by::text, ''), created_at, decided_at
		FROM approval_requests
		WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid
		ORDER BY created_at DESC LIMIT 1`, tenantID, entityType, entityID).
		Scan(&a.ID, &a.EntityType, &a.EntityID, &a.Subject, &a.Mode, &a.State,
			&a.RequestedBy, &a.CreatedAt, &a.DecidedAt)
	if db.IsNotFound(err) {
		return a, ErrApprovalNotFound
	}
	if err != nil {
		return a, err
	}
	steps, err := r.StepsFor(ctx, tenantID, a.ID)
	a.Steps = steps
	return a, err
}

func (r *ChangeRoutes) StepsFor(ctx context.Context, tenantID, requestID string) ([]ApprovalStep, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT s.id, s.request_id::text, s.step_no, s.label, s.approver_kind, s.approver_ref,
		       s.quorum, s.state, s.due_at, s.escalated_at, s.escalate_role, s.decided_at,
		       s.decision_note,
		       COALESCE((SELECT count(*) FROM approval_decisions d
		                 WHERE d.step_id = s.id AND d.decision = 'approved'), 0),
		       EXISTS(SELECT 1 FROM approval_decisions d
		              WHERE d.step_id = s.id AND d.decision = 'rejected')
		FROM approval_steps s
		WHERE s.tenant_id = $1 AND s.request_id = $2::uuid
		ORDER BY s.step_no`, tenantID, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalStep
	for rows.Next() {
		var s ApprovalStep
		if err := rows.Scan(&s.ID, &s.RequestID, &s.StepNo, &s.Label, &s.ApproverKind,
			&s.ApproverRef, &s.Quorum, &s.State, &s.DueAt, &s.EscalatedAt, &s.EscalateRole,
			&s.DecidedAt, &s.Note, &s.Approvals, &s.Rejected); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UserRoles returns the role names held by a user in the tenant.
func (r *ChangeRoutes) UserRoles(ctx context.Context, tenantID, userID string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `SELECT role FROM memberships WHERE tenant_id = $1 AND user_id = $2::uuid`,
		tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RoleMembers expands a role name to member user ids.
func (r *ChangeRoutes) RoleMembers(ctx context.Context, tenantID, role string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `SELECT user_id::text FROM memberships WHERE tenant_id = $1 AND role = $2`,
		tenantID, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// IsTenantMember reports whether userID (any string; non-uuids simply miss)
// holds a membership in the tenant.
func (r *ChangeRoutes) IsTenantMember(ctx context.Context, tenantID, userID string) (bool, error) {
	var ok bool
	err := r.Q.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM memberships WHERE tenant_id = $1::uuid AND user_id::text = $2)`,
		tenantID, userID).Scan(&ok)
	return ok, err
}

// IsCandidate reports whether the actor may decide the given active step.
func (r *ChangeRoutes) IsCandidate(ctx context.Context, tenantID, stepID, actorID string) (bool, error) {
	var kind, ref string
	err := r.Q.QueryRow(ctx, `SELECT approver_kind, approver_ref FROM approval_steps
		WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, stepID).Scan(&kind, &ref)
	if db.IsNotFound(err) {
		return false, ErrStepNotFound
	}
	if err != nil {
		return false, err
	}
	if kind == "user" {
		return kind == "user" && ref == actorID, nil
	}
	roles, err := r.UserRoles(ctx, tenantID, actorID)
	if err != nil {
		return false, err
	}
	for _, role := range roles {
		if role == ref {
			return true, nil
		}
	}
	return false, nil
}

// RecordDecision stores one approver's yes/no on a step.
func (r *ChangeRoutes) RecordDecision(ctx context.Context, tenantID, stepID, actorID, decision, comment string) error {
	// ON CONFLICT, not a caught unique violation: a failed statement aborts the
	// whole Postgres transaction, so the "idempotent" path here would poison
	// every statement after it (25P02 → 500 on a concurrent double-decision).
	_, err := r.Q.Exec(ctx, `
		INSERT INTO approval_decisions (tenant_id, step_id, actor_id, decision, comment)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5)
		ON CONFLICT (step_id, actor_id) DO NOTHING`, tenantID, stepID, actorID, decision, comment)
	return err
}

// ResolveStepAfterDecision applies quorum/rejection math to one step and moves
// the request forward. Called inside the decision transaction:
//   - any reject → step rejected, request rejected (veto model, ITSM standard)
//   - quorum approvals → step approved → sequential: activate next; last step: request approved
//   - parallel: every step decided → request approved
//
// Returns the request's new state ('pending' when more steps remain).
func (r *ChangeRoutes) ResolveStepAfterDecision(ctx context.Context, tenantID, requestID string) (string, error) {
	var mode, state string
	if err := r.Q.QueryRow(ctx, `SELECT mode, state FROM approval_requests
		WHERE tenant_id = $1 AND id = $2::uuid FOR UPDATE`, tenantID, requestID).Scan(&mode, &state); err != nil {
		return "", err
	}
	if state != "pending" {
		return state, nil
	}
	steps, err := r.StepsFor(ctx, tenantID, requestID)
	if err != nil {
		return "", err
	}
	// Veto first: one rejection rejects the request (ITSM standard — the CAB
	// does not vote past a "no"). Undecided steps stay as they are.
	vetoed := false
	for _, st := range steps {
		if st.Rejected && (st.State == "active" || st.State == "waiting") {
			if _, err := r.Q.Exec(ctx, `UPDATE approval_steps SET state = 'rejected', decided_at = clock_timestamp()
				WHERE id = $1::uuid AND state IN ('active','waiting')`, st.ID); err != nil {
				return "", err
			}
			vetoed = true
		}
	}
	if vetoed {
		if _, err := r.Q.Exec(ctx, `
			UPDATE approval_requests SET state = 'rejected', decided_at = clock_timestamp()
			WHERE id = $1::uuid`, requestID); err != nil {
			return "", err
		}
		return "rejected", nil
	}
	// Approve every active step that met quorum; in sequential mode a step
	// only activates when all before it are done (waiting rows queue up).
	for _, st := range steps {
		if st.State == "active" && st.Approvals >= st.Quorum {
			if _, err := r.Q.Exec(ctx, `UPDATE approval_steps SET state = 'approved', decided_at = clock_timestamp()
				WHERE id = $1::uuid AND state = 'active'`, st.ID); err != nil {
				return "", err
			}
		}
	}
	steps, err = r.StepsFor(ctx, tenantID, requestID)
	if err != nil {
		return "", err
	}
	undecided, waiting := 0, []ApprovalStep{}
	for _, st := range steps {
		if st.State == "active" {
			undecided++
		}
		if st.State == "waiting" {
			waiting = append(waiting, st)
		}
	}
	if undecided == 0 && len(waiting) > 0 && mode == "sequential" {
		if _, err := r.Q.Exec(ctx, `UPDATE approval_steps SET state = 'active'
			WHERE id = $1::uuid AND state = 'waiting'`, waiting[0].ID); err != nil {
			return "", err
		}
		return "pending", nil
	}
	if undecided == 0 && len(waiting) == 0 {
		if _, err := r.Q.Exec(ctx, `
			UPDATE approval_requests SET state = 'approved', decided_at = clock_timestamp()
			WHERE id = $1::uuid`, requestID); err != nil {
			return "", err
		}
		return "approved", nil
	}
	return "pending", nil
}

// HasPendingOrApproved reports whether an approval request is pending or
// approved for the entity. Those states freeze risk, impact, and the
// implementation and backout plans: the CAB is voting on that paper, or
// already accepted it.
func (r *ChangeRoutes) HasPendingOrApproved(ctx context.Context, tenantID, entityType, entityID string) (bool, error) {
	var sealed bool
	err := r.Q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM approval_requests
			WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid
			  AND state IN ('pending', 'approved')
		)`, tenantID, entityType, entityID).Scan(&sealed)
	return sealed, err
}

// VoidApprovalsFor cancels a pending or approved request so a material edit
// (a schedule change after the CAB has seen it) must be approved again.
func (r *ChangeRoutes) VoidApprovalsFor(ctx context.Context, tenantID, entityType, entityID string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE approval_requests SET state = 'cancelled', decided_at = clock_timestamp()
		WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid
		  AND state IN ('pending', 'approved')`,
		tenantID, entityType, entityID)
	return err
}

// CancelApprovalsFor voids open requests for an entity (change cancelled,
// or any transition out of approve other than implement).
func (r *ChangeRoutes) CancelApprovalsFor(ctx context.Context, tenantID, entityType, entityID string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE approval_requests SET state = 'cancelled', decided_at = clock_timestamp()
		WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid AND state = 'pending'`,
		tenantID, entityType, entityID)
	return err
}

// PendingStepsForUser lists the active steps this user is a candidate for,
// joined with their entity so "my approvals" is one query.
func (r *ChangeRoutes) PendingStepsForUser(ctx context.Context, tenantID, userID string) ([]ApprovalStep, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT s.id, s.request_id::text, s.step_no, s.label, s.approver_kind, s.approver_ref,
		       s.quorum, s.state, s.due_at, s.escalated_at, s.escalate_role, s.decided_at,
		       s.decision_note, 0, q.subject, q.entity_id::text
		FROM approval_steps s
		JOIN approval_requests q ON q.id = s.request_id
		WHERE s.tenant_id = $1 AND s.state = 'active' AND q.state = 'pending'
		  AND (
			(s.approver_kind = 'user' AND s.approver_ref = $2)
			OR (s.approver_kind = 'role' AND EXISTS (
				SELECT 1 FROM memberships m WHERE m.tenant_id = s.tenant_id AND m.user_id = $2::uuid AND m.role = s.approver_ref))
		  )
		ORDER BY s.due_at NULLS LAST, s.created_at`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalStep
	for rows.Next() {
		var s ApprovalStep
		if err := rows.Scan(&s.ID, &s.RequestID, &s.StepNo, &s.Label, &s.ApproverKind,
			&s.ApproverRef, &s.Quorum, &s.State, &s.DueAt, &s.EscalatedAt, &s.EscalateRole,
			&s.DecidedAt, &s.Note, &s.Approvals, &s.Subject, &s.EntityID); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DueEscalations lists active steps whose due time has passed; the worker
// escalates them (re-point at the escalation role, one-shot guard on escalated_at).
func (r *ChangeRoutes) DueEscalations(ctx context.Context, tenantID string, limit int) ([]ApprovalStep, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := r.Q.Query(ctx, `
		SELECT s.id, s.request_id::text, s.step_no, s.label, s.approver_kind, s.approver_ref,
		       s.quorum, s.state, s.due_at, s.escalated_at, s.escalate_role, s.decided_at,
		       s.decision_note, 0
		FROM approval_steps s
		JOIN approval_requests q ON q.id = s.request_id
		WHERE s.tenant_id = $1 AND s.state = 'active' AND q.state = 'pending'
		  AND s.due_at IS NOT NULL AND s.due_at <= clock_timestamp() AND s.escalated_at IS NULL
		ORDER BY s.due_at LIMIT $2 FOR UPDATE SKIP LOCKED`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalStep
	for rows.Next() {
		var s ApprovalStep
		if err := rows.Scan(&s.ID, &s.RequestID, &s.StepNo, &s.Label, &s.ApproverKind,
			&s.ApproverRef, &s.Quorum, &s.State, &s.DueAt, &s.EscalatedAt, &s.EscalateRole,
			&s.DecidedAt, &s.Note, &s.Approvals); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// EscalateStep re-points a stale step at the escalation role. Guarded: only
// steps that never escalated before flip, so replicas cannot double-escalate.
// A user-scoped step becomes role-scoped; a role step moves up one level
// (agent → manager); manager escalates to admin.
func (r *ChangeRoutes) EscalateStep(ctx context.Context, stepID, newKind, newRef string, extraMins int) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE approval_steps
		SET approver_kind = $2, approver_ref = $3, escalated_at = clock_timestamp(),
		    due_at = clock_timestamp() + $4::interval
		WHERE id = $1::uuid AND state = 'active' AND escalated_at IS NULL`,
		stepID, newKind, newRef, (time.Duration(extraMins) * time.Minute).String())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// SkipStep auto-approves a step (requester == sole approver rule).
func (r *ChangeRoutes) SkipStep(ctx context.Context, stepID, note string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE approval_steps SET state = 'skipped', decided_at = clock_timestamp(), decision_note = $2
		WHERE id = $1::uuid AND state = 'active'`, stepID, note)
	return err
}

// --- conflicts -----------------------------------------------------------------------

// ConflictWindow flags a maintenance window overlapping the change window.
type ConflictWindow struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	StartAt  time.Time `json:"start_at"`
	EndAt    time.Time `json:"end_at"`
	SharesCI string    `json:"shares_ci"`
}

// ChangeFreezeWindow is a global or service-scoped change blackout window.
type ChangeFreezeWindow struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Reason         string    `json:"reason,omitempty"`
	StartsAt       time.Time `json:"starts_at"`
	EndsAt         time.Time `json:"ends_at"`
	ScopeServiceID string    `json:"scope_service_id,omitempty"`
	ScopeService   string    `json:"scope_service,omitempty"`
	Enforcement    string    `json:"enforcement"` // warn|block
	CreatedBy      string    `json:"created_by,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// ChangeConflict is the full report: window clashes + overlapping changes + freeze windows.
type ChangeConflict struct {
	Windows     []ConflictWindow     `json:"windows"`
	Freezes     []ChangeFreezeWindow `json:"freezes,omitempty"`
	Overlapping []struct {
		Number       string     `json:"number"`
		ShortDesc    string     `json:"short_description"`
		State        string     `json:"state"`
		ScheduledEnd *time.Time `json:"scheduled_end,omitempty"`
	} `json:"changes"`
}

// FindConflicts scans maintenance windows and other scheduled changes against
// a change's window + CI set, expanded one hop through ci_relationships so a
// window on the host shadows a change on the VM riding it.
func (r *ChangeRoutes) FindConflicts(ctx context.Context, tenantID string, excludeChangeID string,
	ciIDs []string, start, end time.Time) (ChangeConflict, error) {
	var rep ChangeConflict
	if len(ciIDs) == 0 || start.IsZero() || end.IsZero() {
		return rep, nil
	}
	rows, err := r.Q.Query(ctx, `
		WITH scope AS (
			SELECT (ci)::uuid AS ci_id FROM unnest($2::uuid[]) AS ci
			UNION SELECT r.target_id FROM ci_relationships r
				WHERE r.tenant_id = $1 AND r.source_id = ANY($2::uuid[])
			UNION SELECT r.source_id FROM ci_relationships r
				WHERE r.tenant_id = $1 AND r.target_id = ANY($2::uuid[])
		)
		SELECT w.id, w.name, w.kind, w.start_at, w.end_at, s2.name
		FROM maintenance_windows w
		JOIN LATERAL unnest(w.ci_ids) AS scoped(ci_id) ON TRUE
		JOIN scope sc ON sc.ci_id = scoped.ci_id
		JOIN configuration_items s2 ON s2.id = scoped.ci_id
		WHERE w.tenant_id = $1 AND w.start_at < $4 AND w.end_at > $3
		GROUP BY w.id, w.name, w.kind, w.start_at, w.end_at, s2.name
		ORDER BY w.start_at`, tenantID, ciIDs, start, end)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var w ConflictWindow
		if err := rows.Scan(&w.ID, &w.Name, &w.Kind, &w.StartAt, &w.EndAt, &w.SharesCI); err != nil {
			rows.Close()
			return rep, err
		}
		rep.Windows = append(rep.Windows, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	crows, err := r.Q.Query(ctx, `
		WITH scope AS (
			SELECT (ci)::uuid AS ci_id FROM unnest($3::uuid[]) AS ci
			UNION SELECT r.target_id FROM ci_relationships r
				WHERE r.tenant_id = $1 AND r.source_id = ANY($3::uuid[])
			UNION SELECT r.source_id FROM ci_relationships r
				WHERE r.tenant_id = $1 AND r.target_id = ANY($3::uuid[])
		)
		SELECT DISTINCT o.number, o.short_description, o.state, o.scheduled_end
		FROM changes o
		JOIN (SELECT change_id, ci_id FROM change_ci_links WHERE tenant_id = $1
		      UNION SELECT id, ci_id FROM changes WHERE tenant_id = $1 AND ci_id IS NOT NULL) oc
		  ON oc.change_id = o.id
		JOIN scope sc ON sc.ci_id = oc.ci_id
		WHERE o.tenant_id = $1 AND o.id::text <> $2 AND o.state IN ('schedule','approve','implement','verify')
		  AND o.scheduled_start IS NOT NULL AND o.scheduled_end IS NOT NULL
		  AND o.scheduled_start < $5 AND o.scheduled_end > $4
		ORDER BY o.number`, tenantID, excludeChangeID, ciIDs, start, end)
	if err != nil {
		return rep, err
	}
	defer crows.Close()
	for crows.Next() {
		var v struct {
			Number       string     `json:"number"`
			ShortDesc    string     `json:"short_description"`
			State        string     `json:"state"`
			ScheduledEnd *time.Time `json:"scheduled_end,omitempty"`
		}
		if err := crows.Scan(&v.Number, &v.ShortDesc, &v.State, &v.ScheduledEnd); err != nil {
			return rep, err
		}
		rep.Overlapping = append(rep.Overlapping, v)
	}
	return rep, crows.Err()
}

// --- models + releases ---------------------------------------------------------------

type ChangeModel struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	RiskCap     string          `json:"risk_cap"`
	MaxDurMins  int             `json:"max_duration_mins"`
	ImplPlan    string          `json:"implementation_plan,omitempty"`
	BackoutPlan string          `json:"backout_plan,omitempty"`
	Tasks       json.RawMessage `json:"tasks"`
	NeedsAppr   bool            `json:"requires_approval"`
	IsActive    bool            `json:"is_active"`
}

func (r *ChangeRoutes) ListModels(ctx context.Context, tenantID string) ([]ChangeModel, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, description, risk_cap, max_duration_mins, implementation_plan,
		       backout_plan, tasks, requires_approval, is_active
		FROM change_models WHERE tenant_id = $1 ORDER BY lower(name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChangeModel
	for rows.Next() {
		var m ChangeModel
		if err := rows.Scan(&m.ID, &m.Name, &m.Description, &m.RiskCap, &m.MaxDurMins,
			&m.ImplPlan, &m.BackoutPlan, &m.Tasks, &m.NeedsAppr, &m.IsActive); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (r *ChangeRoutes) GetModelByName(ctx context.Context, tenantID, name string) (ChangeModel, error) {
	var m ChangeModel
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, description, risk_cap, max_duration_mins, implementation_plan,
		       backout_plan, tasks, requires_approval, is_active
		FROM change_models WHERE tenant_id = $1 AND name = $2`, tenantID, name).
		Scan(&m.ID, &m.Name, &m.Description, &m.RiskCap, &m.MaxDurMins,
			&m.ImplPlan, &m.BackoutPlan, &m.Tasks, &m.NeedsAppr, &m.IsActive)
	if db.IsNotFound(err) {
		return m, ErrModelNotFound
	}
	return m, err
}

func (r *ChangeRoutes) UpsertModel(ctx context.Context, tenantID string, m ChangeModel) (string, error) {
	if len(m.Tasks) == 0 {
		m.Tasks = json.RawMessage(`[]`)
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO change_models (tenant_id, name, description, risk_cap, max_duration_mins,
			implementation_plan, backout_plan, tasks, requires_approval, is_active)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			description = EXCLUDED.description, risk_cap = EXCLUDED.risk_cap,
			max_duration_mins = EXCLUDED.max_duration_mins,
			implementation_plan = EXCLUDED.implementation_plan, backout_plan = EXCLUDED.backout_plan,
			tasks = EXCLUDED.tasks, requires_approval = EXCLUDED.requires_approval,
			is_active = EXCLUDED.is_active
		RETURNING id`,
		tenantID, m.Name, m.Description, m.RiskCap, m.MaxDurMins, m.ImplPlan,
		m.BackoutPlan, m.Tasks, m.NeedsAppr, m.IsActive).Scan(&id)
	return id, err
}

func (r *ChangeRoutes) DeleteModel(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM change_models WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrModelNotFound
	}
	return nil
}

type Release struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	PlannedOn   *time.Time `json:"planned_on,omitempty"`
	State       string     `json:"state"`
	ChangeCount int        `json:"change_count"`
}

func (r *ChangeRoutes) ListReleases(ctx context.Context, tenantID string) ([]Release, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT r.id, r.name, r.description, r.planned_on, r.state,
		       (SELECT count(*) FROM changes c WHERE c.release_id = r.id)
		FROM releases r WHERE r.tenant_id = $1 ORDER BY lower(r.name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		var rel Release
		if err := rows.Scan(&rel.ID, &rel.Name, &rel.Description, &rel.PlannedOn, &rel.State,
			&rel.ChangeCount); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}

func (r *ChangeRoutes) UpsertRelease(ctx context.Context, tenantID string, rel Release) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO releases (tenant_id, name, description, planned_on, state)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			description = EXCLUDED.description, planned_on = EXCLUDED.planned_on,
			state = EXCLUDED.state
		RETURNING id`, tenantID, rel.Name, rel.Description, rel.PlannedOn, rel.State).Scan(&id)
	return id, err
}

func (r *ChangeRoutes) GetReleaseByName(ctx context.Context, tenantID, name string) (Release, error) {
	var rel Release
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, description, planned_on, state FROM releases
		WHERE tenant_id = $1 AND name = $2`, tenantID, name).
		Scan(&rel.ID, &rel.Name, &rel.Description, &rel.PlannedOn, &rel.State)
	if db.IsNotFound(err) {
		return rel, ErrReleaseNotFound
	}
	return rel, err
}

// DeleteRelease deletes a release by id.
func (r *ChangeRoutes) DeleteRelease(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM releases WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrReleaseNotFound
	}
	return nil
}

// --- change freeze windows ------------------------------------------------------------

// ListFreezeWindows lists the tenant's change freeze / blackout windows ordered by starts_at.
func (r *ChangeRoutes) ListFreezeWindows(ctx context.Context, tenantID string) ([]ChangeFreezeWindow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT f.id::text, f.name, f.reason, f.starts_at, f.ends_at,
		       COALESCE(f.scope_service_id::text,''), COALESCE(b.name,''),
		       f.enforcement, COALESCE(f.created_by::text,''), f.created_at
		FROM change_freeze_windows f
		LEFT JOIN business_services b ON b.id = f.scope_service_id
		WHERE f.tenant_id = $1::uuid
		ORDER BY f.starts_at, lower(f.name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChangeFreezeWindow{}
	for rows.Next() {
		var f ChangeFreezeWindow
		if err := rows.Scan(&f.ID, &f.Name, &f.Reason, &f.StartsAt, &f.EndsAt,
			&f.ScopeServiceID, &f.ScopeService, &f.Enforcement, &f.CreatedBy, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UpsertFreezeWindow creates or updates a change freeze window by (tenant_id, name).
func (r *ChangeRoutes) UpsertFreezeWindow(ctx context.Context, tenantID string, in ChangeFreezeWindow) (ChangeFreezeWindow, error) {
	var out ChangeFreezeWindow
	err := r.Q.QueryRow(ctx, `
		INSERT INTO change_freeze_windows
		    (tenant_id, name, reason, starts_at, ends_at, scope_service_id, enforcement, created_by)
		VALUES ($1::uuid, $2, $3, $4, $5, NULLIF($6,'')::uuid, $7, NULLIF($8,'')::uuid)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET reason           = EXCLUDED.reason,
		    starts_at        = EXCLUDED.starts_at,
		    ends_at          = EXCLUDED.ends_at,
		    scope_service_id = EXCLUDED.scope_service_id,
		    enforcement      = EXCLUDED.enforcement
		RETURNING id::text, name, reason, starts_at, ends_at,
		          COALESCE(scope_service_id::text,''), '', enforcement,
		          COALESCE(created_by::text,''), created_at`,
		tenantID, in.Name, in.Reason, in.StartsAt, in.EndsAt, in.ScopeServiceID, in.Enforcement, in.CreatedBy).
		Scan(&out.ID, &out.Name, &out.Reason, &out.StartsAt, &out.EndsAt,
			&out.ScopeServiceID, &out.ScopeService, &out.Enforcement, &out.CreatedBy, &out.CreatedAt)
	return out, err
}

// DeleteFreezeWindow deletes a change freeze window by id or name.
func (r *ChangeRoutes) DeleteFreezeWindow(ctx context.Context, tenantID, idOrName string) error {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM change_freeze_windows
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR name = $2::citext)`, tenantID, idOrName)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrFreezeNotFound
	}
	return nil
}

// OverlappingFreezeWindows returns all freeze windows overlapping [start, end] that are
// either global (scope_service_id IS NULL) or scoped to a business service whose CI is in ciIDs.
func (r *ChangeRoutes) OverlappingFreezeWindows(ctx context.Context, tenantID string, ciIDs []string, start, end time.Time) ([]ChangeFreezeWindow, error) {
	if start.IsZero() || end.IsZero() {
		return nil, nil
	}
	if ciIDs == nil {
		ciIDs = []string{}
	}
	rows, err := r.Q.Query(ctx, `
		SELECT f.id::text, f.name, f.reason, f.starts_at, f.ends_at,
		       COALESCE(f.scope_service_id::text,''), COALESCE(b.name,''),
		       f.enforcement, COALESCE(f.created_by::text,''), f.created_at
		FROM change_freeze_windows f
		LEFT JOIN business_services b ON b.id = f.scope_service_id
		WHERE f.tenant_id = $1::uuid
		  AND f.starts_at < $3 AND f.ends_at > $2
		  AND (f.scope_service_id IS NULL OR b.ci_id = ANY($4::uuid[]))
		ORDER BY f.starts_at`, tenantID, start, end, ciIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChangeFreezeWindow{}
	for rows.Next() {
		var f ChangeFreezeWindow
		if err := rows.Scan(&f.ID, &f.Name, &f.Reason, &f.StartsAt, &f.EndsAt,
			&f.ScopeServiceID, &f.ScopeService, &f.Enforcement, &f.CreatedBy, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ResolveServiceRef resolves a business service id or name in the tenant.
func (r *ChangeRoutes) ResolveServiceRef(ctx context.Context, tenantID, ref string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM business_services
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR name = $2::citext) LIMIT 1`,
		tenantID, ref).Scan(&id)
	return id, err
}

// itoa64 renders counter values as 4-digit suffixes; big values print raw.
func itoa64(n int64) string {
	if n < 10000 {
		return cmdbItoa(int(n))
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
