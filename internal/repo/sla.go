package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ErrSLAPolicyNotFound, ErrSLACalendarNotFound, ErrTimerNotFound: typed misses so
// services can map to problem+json without string matching.
var (
	ErrSLAPolicyNotFound   = errors.New("sla: policy not found")
	ErrSLACalendarNotFound = errors.New("sla: calendar not found")
	ErrSLATimerNotFound    = errors.New("sla: timer not found")
)

// --- calendars ---------------------------------------------------------------

// SLACalendarRow is one stored working-hours definition.
type SLACalendarRow struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Timezone    string          `json:"timezone"`
	Hours       json.RawMessage `json:"hours"`
	IsActive    bool            `json:"is_active"`
	Exceptions  []CalendarDay   `json:"exceptions,omitempty"`
}

// CalendarDay is one stored exception row.
type CalendarDay struct {
	Day   string          `json:"day"`
	Name  string          `json:"name,omitempty"`
	Kind  string          `json:"kind"`
	Hours json.RawMessage `json:"hours,omitempty"`
}

// SLARoutes all SLA SQL. Like every repo it takes a Querier so it works inside
// or outside a transaction.
type SLARoutes struct {
	Q db.Querier
}

// NewSLA wraps a pool or tx.
func NewSLA(q db.Querier) *SLARoutes { return &SLARoutes{Q: q} }

func (r *SLARoutes) ListCalendars(ctx context.Context, tenantID string) ([]SLACalendarRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, description, timezone, hours, is_active
		FROM sla_calendars WHERE tenant_id = $1::uuid ORDER BY lower(name)`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SLACalendarRow
	for rows.Next() {
		var c SLACalendarRow
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.Timezone, &c.Hours, &c.IsActive); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		exc, err := r.ListExceptions(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Exceptions = exc
	}
	return out, nil
}

func (r *SLARoutes) ListExceptions(ctx context.Context, calendarID string) ([]CalendarDay, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT day::text, name, kind, hours FROM calendar_exceptions
		WHERE calendar_id = $1::uuid ORDER BY day`, calendarID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarDay
	for rows.Next() {
		var d CalendarDay
		if err := rows.Scan(&d.Day, &d.Name, &d.Kind, &d.Hours); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpsertCalendar replaces (or creates) a calendar and swaps its exception set
// wholesale — the same semantics groups use for members.
func (r *SLARoutes) UpsertCalendar(ctx context.Context, tenantID, name, desc, tz string, hours json.RawMessage, excs []CalendarDay, active bool) (string, error) {
	if len(hours) == 0 {
		hours = json.RawMessage(`{}`)
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO sla_calendars (tenant_id, name, description, timezone, hours, is_active)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description = EXCLUDED.description, timezone = EXCLUDED.timezone,
		    hours = EXCLUDED.hours, is_active = EXCLUDED.is_active
		RETURNING id`,
		tenantID, name, desc, tz, hours, active).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err := r.Q.Exec(ctx, `DELETE FROM calendar_exceptions WHERE calendar_id = $1`, id); err != nil {
		return "", err
	}
	for _, d := range excs {
		kind := d.Kind
		if kind == "" {
			kind = "off"
		}
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO calendar_exceptions (tenant_id, calendar_id, day, name, kind, hours)
			VALUES ($1, $2, $3::date, $4, $5, $6)`,
			tenantID, id, d.Day, d.Name, kind, d.Hours); err != nil {
			return "", err
		}
	}
	return id, nil
}

func (r *SLARoutes) DeleteCalendar(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM sla_calendars WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSLACalendarNotFound
	}
	return nil
}

func (r *SLARoutes) GetCalendarByName(ctx context.Context, tenantID, name string) (*SLACalendarRow, error) {
	var c SLACalendarRow
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, description, timezone, hours, is_active
		FROM sla_calendars WHERE tenant_id = $1 AND lower(name) = lower($2)`,
		tenantID, name).Scan(&c.ID, &c.Name, &c.Description, &c.Timezone, &c.Hours, &c.IsActive)
	if db.IsNotFound(err) {
		return nil, ErrSLACalendarNotFound
	}
	if err != nil {
		return nil, err
	}
	c.Exceptions, err = r.ListExceptions(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// --- policies ----------------------------------------------------------------

// SLAPolicyRow is one stored policy. Conditions keep their raw jsonb shape; the
// service parses and validates before writing.
type SLAPolicyRow struct {
	ID                string          `json:"id"`
	Name              string          `json:"name"`
	Description       string          `json:"description,omitempty"`
	Sort              int             `json:"sort"`
	IsActive          bool            `json:"is_active"`
	Conditions        json.RawMessage `json:"conditions"`
	CalendarID        *string         `json:"calendar_id,omitempty"`
	CalendarName      string          `json:"calendar_name,omitempty"`
	FirstResponseMins *int            `json:"first_response_minutes,omitempty"`
	FirstFixMins      *int            `json:"first_fix_minutes,omitempty"`
	ResolutionMins    *int            `json:"resolution_minutes,omitempty"`
	WarnPercent       int             `json:"warn_percent"`
	PauseStatuses     []string        `json:"pause_statuses"`
	EscalateGroup     string          `json:"escalate_group,omitempty"`
	EscalatePriority  string          `json:"escalate_priority,omitempty"`
}

const slaPolicyCols = `p.id, p.name, p.description, p.sort, p.is_active, p.conditions,
	p.calendar_id, COALESCE(c.name, ''), p.first_response_mins, p.first_fix_mins,
	p.resolution_mins, p.warn_percent, p.pause_statuses,
	COALESCE(p.escalate_group, ''), COALESCE(p.escalate_priority, '')`

func scanPolicy(scan func(dest ...any) error) (SLAPolicyRow, error) {
	var p SLAPolicyRow
	err := scan(&p.ID, &p.Name, &p.Description, &p.Sort, &p.IsActive, &p.Conditions,
		&p.CalendarID, &p.CalendarName, &p.FirstResponseMins, &p.FirstFixMins,
		&p.ResolutionMins, &p.WarnPercent, &p.PauseStatuses, &p.EscalateGroup, &p.EscalatePriority)
	return p, err
}

func (r *SLARoutes) ListPolicies(ctx context.Context, tenantID string) ([]SLAPolicyRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT `+slaPolicyCols+` FROM sla_policies p
		LEFT JOIN sla_calendars c ON c.id = p.calendar_id
		WHERE p.tenant_id = $1 ORDER BY p.sort, lower(p.name)`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SLAPolicyRow
	for rows.Next() {
		p, err := scanPolicy(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (r *SLARoutes) GetPolicyByName(ctx context.Context, tenantID, name string) (SLAPolicyRow, error) {
	row := r.Q.QueryRow(ctx, `
		SELECT `+slaPolicyCols+` FROM sla_policies p
		LEFT JOIN sla_calendars c ON c.id = p.calendar_id
		WHERE p.tenant_id = $1 AND lower(p.name) = lower($2)`, tenantID, name)
	return scanPolicy(row.Scan)
}

func (r *SLARoutes) UpsertPolicy(ctx context.Context, tenantID string, p SLAPolicyRow, calendarID *string) (string, error) {
	if len(p.Conditions) == 0 {
		p.Conditions = json.RawMessage(`[]`)
	}
	if p.PauseStatuses == nil {
		p.PauseStatuses = []string{}
	}
	var escGroup, escPriority any
	if p.EscalateGroup != "" {
		escGroup = p.EscalateGroup
	}
	if p.EscalatePriority != "" {
		escPriority = p.EscalatePriority
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO sla_policies (tenant_id, name, description, sort, is_active, conditions,
			calendar_id, first_response_mins, first_fix_mins, resolution_mins, warn_percent,
			pause_statuses, escalate_group, escalate_priority)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			description = EXCLUDED.description, sort = EXCLUDED.sort,
			is_active = EXCLUDED.is_active, conditions = EXCLUDED.conditions,
			calendar_id = EXCLUDED.calendar_id,
			first_response_mins = EXCLUDED.first_response_mins,
			first_fix_mins = EXCLUDED.first_fix_mins,
			resolution_mins = EXCLUDED.resolution_mins,
			warn_percent = EXCLUDED.warn_percent,
			pause_statuses = EXCLUDED.pause_statuses,
			escalate_group = EXCLUDED.escalate_group,
			escalate_priority = EXCLUDED.escalate_priority
		RETURNING id`,
		tenantID, p.Name, p.Description, p.Sort, p.IsActive, p.Conditions,
		calendarID, p.FirstResponseMins, p.FirstFixMins, p.ResolutionMins,
		p.WarnPercent, p.PauseStatuses, escGroup, escPriority).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, nil
}

func (r *SLARoutes) DeletePolicy(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM sla_policies WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSLAPolicyNotFound
	}
	return nil
}

// calendarByID loads one calendar for the engine (joins exceptions in Go).
func (r *SLARoutes) CalendarByID(ctx context.Context, tenantID, id string) (*SLACalendarRow, error) {
	var c SLACalendarRow
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, description, timezone, hours, is_active
		FROM sla_calendars WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id).
		Scan(&c.ID, &c.Name, &c.Description, &c.Timezone, &c.Hours, &c.IsActive)
	if db.IsNotFound(err) {
		return nil, ErrSLACalendarNotFound
	}
	if err != nil {
		return nil, err
	}
	c.Exceptions, err = r.ListExceptions(ctx, c.ID)
	return &c, err
}

// --- timers --------------------------------------------------------------------

// SLATimerRow is one timer. CompletedLate is computed on read, never stored.
type SLATimerRow struct {
	ID           string     `json:"id"`
	TenantID     string     `json:"-"`
	TicketID     string     `json:"ticket_id"`
	TicketNumber string     `json:"ticket_number,omitempty"`
	TicketTitle  string     `json:"ticket_title,omitempty"`
	TicketState  string     `json:"ticket_state,omitempty"` // open | resolved | closed
	AssigneeID   *string    `json:"assignee_id,omitempty"`
	RequesterID  *string    `json:"requester_id,omitempty"`
	PolicyID     string     `json:"policy_id"`
	PolicyName   string     `json:"policy_name"`
	Kind         string     `json:"kind"`
	AnchorAt     time.Time  `json:"anchor_at"`
	TargetMs     int64      `json:"target_ms"`
	RemainingMs  int64      `json:"remaining_ms"`
	State        string     `json:"state"`
	DueAt        *time.Time `json:"due_at,omitempty"`
	WarnAt       *time.Time `json:"warn_at,omitempty"`
	WarnedAt     *time.Time `json:"warned_at,omitempty"`
	BreachedAt   *time.Time `json:"breached_at,omitempty"`
	PausedAt     *time.Time `json:"paused_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

// CompletedLate reports whether the timer finished after its contractual due time.
func (t SLATimerRow) CompletedLate() bool {
	return t.CompletedAt != nil && t.DueAt != nil && t.CompletedAt.After(*t.DueAt)
}

func (r *SLARoutes) InsertTimer(ctx context.Context, t SLATimerRow) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO sla_timers (tenant_id, ticket_id, policy_id, kind, anchor_at, target_ms,
			remaining_ms, state, due_at, warn_at, paused_at, completed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (ticket_id, kind) DO UPDATE SET
			policy_id = EXCLUDED.policy_id,
			anchor_at = EXCLUDED.anchor_at,
			target_ms = EXCLUDED.target_ms,
			remaining_ms = EXCLUDED.remaining_ms,
			state = EXCLUDED.state,
			due_at = EXCLUDED.due_at,
			warn_at = EXCLUDED.warn_at,
			paused_at = EXCLUDED.paused_at,
			completed_at = EXCLUDED.completed_at,
			warned_at = NULL,
			fail_attempts = 0,
			next_attempt_at = NULL,
			updated_at = clock_timestamp()
		WHERE sla_timers.state <> 'completed'
		  AND sla_timers.breached_at IS NULL
		RETURNING id`,
		t.TenantID, t.TicketID, t.PolicyID, t.Kind, t.AnchorAt, t.TargetMs,
		t.RemainingMs, t.State, t.DueAt, t.WarnAt, t.PausedAt, t.CompletedAt).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil // already had this phase; keep the existing timer
	}
	return id, err
}

// ReplaceTimer updates an active (running/paused) timer when a ticket update
// switches to a higher-priority or different SLA policy.
func (r *SLARoutes) ReplaceTimer(ctx context.Context, id string, t SLATimerRow) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers
		SET policy_id = $2, anchor_at = $3, target_ms = $4, remaining_ms = $5,
		    state = $6, due_at = $7, warn_at = $8, warned_at = NULL, breached_at = NULL,
		    paused_at = $9, completed_at = NULL, fail_attempts = 0, next_attempt_at = NULL
		WHERE id = $1 AND state IN ('running', 'paused', 'cancelled', 'completed')`,
		id, t.PolicyID, t.AnchorAt, t.TargetMs, t.RemainingMs, t.State, t.DueAt, t.WarnAt, t.PausedAt)
	return err
}

// MarkTimerCompleted stamps the finish; the breach stamp stays as history.
func (r *SLARoutes) MarkTimerCompleted(ctx context.Context, id string, at time.Time) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers SET state = 'completed', completed_at = $2, paused_at = NULL
		WHERE id = $1 AND state IN ('running', 'paused')`, id, at)
	return err
}

func (r *SLARoutes) MarkTimerPaused(ctx context.Context, id string, remainingMs int64, at time.Time) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers SET state = 'paused', remaining_ms = $2, paused_at = $3
		WHERE id = $1 AND state = 'running'`, id, remainingMs, at)
	return err
}

func (r *SLARoutes) MarkTimerResumed(ctx context.Context, id string, now, due, warn time.Time, remainingMs int64) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers SET state = 'running', due_at = $2, warn_at = $3,
			remaining_ms = $4, paused_at = NULL, anchor_at = $5
		WHERE id = $1 AND state = 'paused'`, id, due, warn, remainingMs, now)
	return err
}

func (r *SLARoutes) MarkTimerBreached(ctx context.Context, id string, at time.Time) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE sla_timers SET breached_at = $2 WHERE id = $1 AND breached_at IS NULL AND state = 'running'`, id, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSLATimerNotFound // someone else claimed this breach first
	}
	return nil
}

// PriorityRaises reports whether next is strictly more severe than current.
// Escalation uses it so a breach cannot demote a ticket.
func PriorityRaises(current, next string) bool {
	rank := func(p string) int {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "critical":
			return 4
		case "high":
			return 3
		case "medium":
			return 2
		case "low":
			return 1
		default:
			return 0
		}
	}
	return rank(next) > rank(current)
}

// DeferTimer records a failed escalation attempt and pushes the timer out of
// the claim window. The delay matches sla.FailureBackoff: 2^min(attempts,6) * 30s
// using the pre-increment attempt count.
func (r *SLARoutes) DeferTimer(ctx context.Context, id string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers
		SET next_attempt_at = clock_timestamp() + (power(2, LEAST(fail_attempts, 6))::int * interval '30 seconds'),
		    fail_attempts = fail_attempts + 1
		WHERE id = $1::uuid`, id)
	return err
}

func (r *SLARoutes) MarkTimerWarned(ctx context.Context, id string, at time.Time) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE sla_timers SET warned_at = $2 WHERE id = $1 AND warned_at IS NULL AND state = 'running'`, id, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSLATimerNotFound
	}
	return nil
}

// DeleteCompletedTicketTimers clears finished timers; recompute re-seeds them.
func (r *SLARoutes) DeleteCompletedTicketTimers(ctx context.Context, tenantID, ticketID string) error {
	_, err := r.Q.Exec(ctx, `
		DELETE FROM sla_timers WHERE tenant_id = $1 AND ticket_id = $2 AND state = 'completed'`,
		tenantID, ticketID)
	return err
}

func (r *SLARoutes) CancelTicketTimers(ctx context.Context, tenantID, ticketID string) (int, error) {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM sla_timers WHERE tenant_id = $1 AND ticket_id = $2 AND state IN ('running','paused')`,
		tenantID, ticketID)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// CancelTimer stops one obsolete active timer while leaving its history
// available for audit. A later matching policy may reactivate the phase.
func (r *SLARoutes) CancelTimer(ctx context.Context, id string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE sla_timers
		SET state = 'cancelled', due_at = NULL, warn_at = NULL, paused_at = NULL
		WHERE id = $1 AND state IN ('running', 'paused')`, id)
	return err
}

// ListTicketTimers fetches every timer of one ticket plus what the breach
// engine needs from the ticket row (number, state, principals).
func (r *SLARoutes) ListTicketTimers(ctx context.Context, tenantID, ticketID string) ([]SLATimerRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.tenant_id, t.ticket_id, tk.number, tk.title, ts.category,
		       tk.assignee_id, tk.requester_id, t.policy_id, p.name, t.kind,
		       t.anchor_at, t.target_ms, t.remaining_ms, t.state, t.due_at, t.warn_at,
		       t.warned_at, t.breached_at, t.paused_at, t.completed_at
		FROM sla_timers t
		JOIN sla_policies p ON p.id = t.policy_id
		JOIN tickets tk ON tk.id = t.ticket_id
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE t.tenant_id = $1 AND t.ticket_id = $2
		ORDER BY t.kind`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTimers(rows)
}

func (r *SLARoutes) timerByID(ctx context.Context, id string) (SLATimerRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.tenant_id, t.ticket_id, tk.number, tk.title, ts.category,
		       tk.assignee_id, tk.requester_id, t.policy_id, p.name, t.kind,
		       t.anchor_at, t.target_ms, t.remaining_ms, t.state, t.due_at, t.warn_at,
		       t.warned_at, t.breached_at, t.paused_at, t.completed_at
		FROM sla_timers t
		JOIN sla_policies p ON p.id = t.policy_id
		JOIN tickets tk ON tk.id = t.ticket_id
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE t.id = $1`, id)
	if err != nil {
		return SLATimerRow{}, err
	}
	defer rows.Close()
	list, err := scanTimers(rows)
	if err != nil {
		return SLATimerRow{}, err
	}
	if len(list) == 0 {
		return SLATimerRow{}, ErrSLATimerNotFound
	}
	return list[0], nil
}

func scanTimers(rows pgx.Rows) ([]SLATimerRow, error) {
	var out []SLATimerRow
	for rows.Next() {
		var t SLATimerRow
		if err := rows.Scan(&t.ID, &t.TenantID, &t.TicketID, &t.TicketNumber, &t.TicketTitle,
			&t.TicketState, &t.AssigneeID, &t.RequesterID, &t.PolicyID, &t.PolicyName,
			&t.Kind, &t.AnchorAt, &t.TargetMs, &t.RemainingMs, &t.State, &t.DueAt,
			&t.WarnAt, &t.WarnedAt, &t.BreachedAt, &t.PausedAt, &t.CompletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- watch queries for the worker tick ----------------------------------------

// claimDueTimers atomically grabs running timers whose clock hit (kind=breach)
// or whose warning point passed (kind=warn), one row lock per timer.
func (r *SLARoutes) claimDueTimers(ctx context.Context, kind string, limit int) ([]SLATimerRow, error) {
	where := `t.state = 'running' AND t.breached_at IS NULL AND t.due_at <= clock_timestamp()
		AND (t.next_attempt_at IS NULL OR t.next_attempt_at <= clock_timestamp())
		AND ts.category NOT IN ('resolved', 'closed', 'canceled')`
	if kind == "warn" {
		where = `t.state = 'running' AND t.warned_at IS NULL AND t.warn_at <= clock_timestamp() AND t.due_at > clock_timestamp()
		AND (t.next_attempt_at IS NULL OR t.next_attempt_at <= clock_timestamp())
		AND ts.category NOT IN ('resolved', 'closed', 'canceled')`
	}
	rows, err := r.Q.Query(ctx, `
		WITH picked AS (
			SELECT t.id FROM sla_timers t
			JOIN tickets tk ON tk.id = t.ticket_id
			JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
			WHERE `+where+`
			ORDER BY t.due_at NULLS LAST
			FOR UPDATE OF t SKIP LOCKED
			LIMIT $1
		)
		SELECT t.id, t.tenant_id, t.ticket_id, tk.number, tk.title, ts.category,
		       tk.assignee_id, tk.requester_id, t.policy_id, p.name, t.kind,
		       t.anchor_at, t.target_ms, t.remaining_ms, t.state, t.due_at, t.warn_at,
		       t.warned_at, t.breached_at, t.paused_at, t.completed_at
		FROM sla_timers t
		JOIN picked pk ON pk.id = t.id
		JOIN sla_policies p ON p.id = t.policy_id
		JOIN tickets tk ON tk.id = t.ticket_id
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTimers(rows)
}

func (r *SLARoutes) ClaimBreaches(ctx context.Context, limit int) ([]SLATimerRow, error) {
	return r.claimDueTimers(ctx, "breach", limit)
}
func (r *SLARoutes) ClaimWarnings(ctx context.Context, limit int) ([]SLATimerRow, error) {
	return r.claimDueTimers(ctx, "warn", limit)
}

// ListRunningTimers shows the live board: every running timer, breaches first,
// bounded so the dashboard stays cheap. Live remaining is computed in the
// service (calendar-aware), here we only hand out the facts.
func (r *SLARoutes) ListRunningTimers(ctx context.Context, tenantID string, limit int) ([]SLATimerRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.tenant_id, t.ticket_id, tk.number, tk.title, ts.category,
		       tk.assignee_id, tk.requester_id, t.policy_id, p.name, t.kind,
		       t.anchor_at, t.target_ms, t.remaining_ms, t.state, t.due_at, t.warn_at,
		       t.warned_at, t.breached_at, t.paused_at, t.completed_at
		FROM sla_timers t
		JOIN sla_policies p ON p.id = t.policy_id
		JOIN tickets tk ON tk.id = t.ticket_id
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE t.tenant_id = $1 AND t.state IN ('running', 'paused')
		ORDER BY (t.breached_at IS NULL), t.due_at NULLS LAST
		LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTimers(rows)
}

// PolicyWatch returns the escalation knobs for one policy (tick runs after claim).
func (r *SLARoutes) PolicyWatch(ctx context.Context, policyID string) (escalateGroup, escalatePriority string, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT COALESCE(escalate_group, ''), COALESCE(escalate_priority, '')
		FROM sla_policies WHERE id = $1::uuid`, policyID).Scan(&escalateGroup, &escalatePriority)
	if db.IsNotFound(err) {
		return "", "", ErrSLAPolicyNotFound
	}
	return
}

// EscalateTicket applies breach reactions atomically: optional priority bump and
// reassignment to another group's queue. It writes through the same columns the
// ticket service uses, stamps activity, and bumps version like any other writer.
func (r *SLARoutes) EscalateTicket(ctx context.Context, tenantID, ticketID, actorEmail, priority, groupName string) error {
	var sets []string
	var args []any
	idx := 2 // $1 = tenant, $2 = ticket are already bound
	add := func(expr string, arg any) {
		idx++
		args = append(args, arg)
		sets = append(sets, fmt.Sprintf(expr, idx))
	}
	if priority != "" {
		var current string
		if err := r.Q.QueryRow(ctx, `SELECT priority FROM tickets WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, ticketID).Scan(&current); err != nil {
			return err
		}
		// A breach may raise priority. It must not demote a ticket that is
		// already more severe than the policy's escalate_priority.
		if PriorityRaises(current, priority) {
			add("priority = $%d", priority)
		}
	}
	if groupName != "" {
		add(`group_id = COALESCE((SELECT id FROM groups WHERE tenant_id = $1 AND name = $%d), group_id)`, groupName)
		// A group can own more than one queue. The unscoped subquery raises
		// 21000 and the timer stays due forever. Take the lowest sort, then
		// the oldest, then the id.
		add(`queue_id = COALESCE((SELECT q.id FROM queues q WHERE q.tenant_id = $1 AND q.group_id = (SELECT id FROM groups WHERE tenant_id = $1 AND name = $%d) ORDER BY q.sort, q.created_at, q.id LIMIT 1), queue_id)`, groupName)
	}
	if len(sets) == 0 {
		return nil
	}
	if _, err := r.Q.Exec(ctx, fmt.Sprintf(
		"UPDATE tickets SET %s, version = version + 1 WHERE tenant_id = $1 AND id = $2::uuid",
		strings.Join(sets, ", ")), append([]any{tenantID, ticketID}, args...)...); err != nil {
		return err
	}
	details, _ := json.Marshal(map[string]string{"priority": priority, "group": groupName})
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_activities (tenant_id, ticket_id, actor_id, actor_email, via, action, field, old_value, new_value, payload)
		VALUES ($1, $2, NULL, $3, 'system', 'sla_escalated', '', '', '', $4)`,
		tenantID, ticketID, actorEmail, details)
	return err
}

// --- audit + outbox ------------------------------------------------------------

func (r *SLARoutes) AddEvent(ctx context.Context, tenantID, ticketID, timerID, policyName, kind, event string, payload json.RawMessage) error {
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO sla_events (tenant_id, ticket_id, timer_id, policy_name, kind, event, payload)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7)`,
		tenantID, ticketID, timerID, policyName, kind, event, payload)
	return err
}

func (r *SLARoutes) EmitOutbox(ctx context.Context, tenantID, ticketID, eventType string, payload json.RawMessage) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1, 'sla', $2, $3, $4, '{}'::jsonb)`, tenantID, ticketID, eventType, payload)
	return err
}

// --- responses + reporting -------------------------------------------------------

// TimerForTicketKind returns the single timer of a kind for a ticket, or ErrSLATimerNotFound.
func (r *SLARoutes) TimerForTicketKind(ctx context.Context, tenantID, ticketID, kind string) (SLATimerRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.tenant_id, t.ticket_id, tk.number, tk.title, ts.category,
		       tk.assignee_id, tk.requester_id, t.policy_id, p.name, t.kind,
		       t.anchor_at, t.target_ms, t.remaining_ms, t.state, t.due_at, t.warn_at,
		       t.warned_at, t.breached_at, t.paused_at, t.completed_at
		FROM sla_timers t
		JOIN sla_policies p ON p.id = t.policy_id
		JOIN tickets tk ON tk.id = t.ticket_id
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE t.tenant_id = $1 AND t.ticket_id = $2 AND t.kind = $3`, tenantID, ticketID, kind)
	if err != nil {
		return SLATimerRow{}, err
	}
	defer rows.Close()
	list, err := scanTimers(rows)
	if err != nil {
		return SLATimerRow{}, err
	}
	if len(list) == 0 {
		return SLATimerRow{}, ErrSLATimerNotFound
	}
	return list[0], nil
}

// LastRequesterCommentAt finds the newest public reply by the requester (the gate
// for first_fix: a fix means fixing the *customer's* latest word).
func (r *SLARoutes) LastRequesterCommentAt(ctx context.Context, tenantID, ticketID string) (*time.Time, error) {
	var t *time.Time
	err := r.Q.QueryRow(ctx, `
		SELECT max(c.created_at) FROM ticket_comments c
		JOIN tickets tk ON tk.id = c.ticket_id AND tk.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1 AND c.ticket_id = $2 AND c.visibility = 'public' AND tk.requester_id = c.author_id`, tenantID, ticketID).Scan(&t)
	if db.IsNotFound(err) {
		return nil, nil
	}
	return t, err
}

// GroupMemberIDs lists the user ids of a group (breach notifications for the
// escalated team). Missing group is not an error: empty list.
func (r *SLARoutes) GroupMemberIDs(ctx context.Context, tenantID, groupName string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT gm.user_id FROM group_members gm
		JOIN groups g ON g.id = gm.group_id
		WHERE g.tenant_id = $1 AND g.name = $2`, tenantID, groupName)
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

// OpenTicketsForRecompute lists open ticket ids (not resolved/closed) so recalc
// can rebuild their timer set.
func (r *SLARoutes) OpenTicketsForRecompute(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT tk.id
		FROM tickets tk
		JOIN ticket_statuses ts ON ts.ticket_type_id = tk.ticket_type_id AND ts.name = tk.status
		WHERE tk.tenant_id = $1 AND ts.category NOT IN ('resolved', 'closed')
		ORDER BY tk.created_at`, tenantID)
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

// ReportRow aggregates attainment facts since a point in time.
type ReportRow struct {
	CompletedOnTime int
	CompletedLate   int
	OpenBreached    int
	Running         int
	AtRisk          int
	Overdue1h       int
	Overdue24h      int
	OverdueMore     int
}

func (r *SLARoutes) Attainment(ctx context.Context, tenantID string, since, now time.Time) (ReportRow, error) {
	var rep ReportRow
	err := r.Q.QueryRow(ctx, `
		SELECT
		  count(*) FILTER (WHERE state = 'completed' AND completed_at IS NOT NULL
		                         AND due_at IS NOT NULL AND completed_at <= due_at)::int,
		  count(*) FILTER (WHERE state = 'completed' AND completed_at IS NOT NULL
		                         AND due_at IS NOT NULL AND completed_at > due_at)::int,
		  count(*) FILTER (WHERE state = 'running' AND breached_at IS NOT NULL)::int,
		  count(*) FILTER (WHERE state = 'running')::int,
		  count(*) FILTER (WHERE state = 'running' AND breached_at IS NULL AND warned_at IS NOT NULL)::int,
		  count(*) FILTER (WHERE state = 'running' AND due_at < $3::timestamptz - interval '1 day')::int,
		  count(*) FILTER (WHERE state = 'running' AND due_at <= $3::timestamptz
		                         AND due_at > $3::timestamptz - interval '1 hour')::int,
		  count(*) FILTER (WHERE state = 'running' AND due_at <= $3::timestamptz - interval '1 hour'
		                         AND due_at >= $3::timestamptz - interval '1 day')::int
		FROM sla_timers WHERE tenant_id = $1 AND created_at >= $2`,
		tenantID, since, now).Scan(&rep.CompletedOnTime, &rep.CompletedLate, &rep.OpenBreached,
		&rep.Running, &rep.AtRisk, &rep.OverdueMore, &rep.Overdue1h, &rep.Overdue24h)
	return rep, err
}

// BreachReason aggregates breached timers by policy + phase since a date.
type BreachReason struct {
	Policy string `json:"policy"`
	Kind   string `json:"kind"`
	Count  int    `json:"count"`
}

func (r *SLARoutes) BreachReasons(ctx context.Context, tenantID string, since time.Time) ([]BreachReason, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT policy_name, kind, count(*)::int
		FROM sla_events
		WHERE tenant_id = $1 AND event = 'breached' AND at >= $2
		GROUP BY policy_name, kind ORDER BY count(*) DESC`, tenantID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BreachReason
	for rows.Next() {
		var b BreachReason
		if err := rows.Scan(&b.Policy, &b.Kind, &b.Count); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
