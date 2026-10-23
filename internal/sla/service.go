package sla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Domain errors mapped to problem+json by the transport layer.
var (
	ErrInvalid  = errors.New("sla: invalid input")
	ErrNotFound = errors.New("sla: not found")
	ErrNoActor  = errors.New("sla: no actor in context")
)

// Service owns policies, calendars, timers, and the worker tick. Like every
// domain service it resolves the actor from ctx and checks authz inside — REST
// and MCP call these same methods.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	clock  clock.Clock
	// auditor, when set, records governance-relevant config changes to the
	// tamper-evident trail. Nil means auditing is not installed.
	auditor *audit.Service
	// calendar parse cache: policies embed their calendar on load; a bounded
	// memo keeps reads and the tick from re-parsing jsonb constantly. Guarded:
	// HTTP requests run concurrently and may fill the memo in parallel.
	calMu sync.Mutex
	cache map[string]*Calendar
}

// New builds the SLA service. A nil clock defaults to wall time.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.Real{}
	}
	return &Service{cfg: cfg, pool: pool, logger: logger.With("component", "sla"), clock: clk, cache: map[string]*Calendar{}}
}

func (s *Service) repo(ctx context.Context) *repo.SLARoutes {
	return repo.NewSLA(db.QuerierFrom(ctx, s.pool))
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, ErrNoActor
	}
	return a, nil
}

// --- calendars ---------------------------------------------------------------

// CalendarInput is the write shape for a working-hours calendar.
type CalendarInput struct {
	Description string             `json:"description,omitempty"`
	Timezone    string             `json:"timezone,omitempty"` // default UTC
	Hours       json.RawMessage    `json:"hours"`
	Exceptions  []repo.CalendarDay `json:"exceptions,omitempty"`
	IsActive    *bool              `json:"is_active,omitempty"`
}

func (s *Service) ListCalendars(ctx context.Context) ([]repo.SLACalendarRow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.SLARead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListCalendars(ctx, a.TenantID)
}

func (s *Service) UpsertCalendar(ctx context.Context, name string, in CalendarInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.SLAConfig); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("sla: calendar name too short: %w", ErrInvalid)
	}
	tz := strings.TrimSpace(in.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	// Parse what we were handed before writing anything — bad hours must not land.
	excs, err := toExcs(in.Exceptions)
	if err != nil {
		return "", fmt.Errorf("sla: %w: %w", ErrInvalid, err)
	}
	if _, err := ParseCalendar(name, tz, in.Hours, excs); err != nil {
		return "", fmt.Errorf("sla: %w: %w", ErrInvalid, err)
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var uerr error
		id, uerr = repo.NewSLA(q).UpsertCalendar(ctx, a.TenantID, name, in.Description, tz, in.Hours, in.Exceptions, active)
		if uerr != nil {
			return uerr
		}
		return s.auditLog(ctx, "sla.calendar.upsert", "sla_calendar", name, "calendar defined or updated", map[string]any{"id": id, "timezone": tz})
	})
	if err != nil {
		return "", err
	}
	s.invalidate(name)
	return id, nil
}

func toExcs(days []repo.CalendarDay) ([]Exception, error) {
	out := make([]Exception, 0, len(days))
	for _, d := range days {
		var hours *DayHours
		if len(d.Hours) > 0 {
			parsed, err := parseDayHours(d.Hours)
			if err != nil {
				return nil, fmt.Errorf("exception %s: %w", d.Day, err)
			}
			hours = &parsed
		}
		if strings.EqualFold(d.Kind, "work") && (hours == nil || !dayHoursOpen(*hours)) {
			return nil, fmt.Errorf("exception %s: work hours are required", d.Day)
		}
		out = append(out, Exception{Day: d.Day, Name: d.Name, Kind: d.Kind, Hours: hours})
	}
	return out, nil
}

func (s *Service) DeleteCalendar(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.SLAConfig); err != nil {
		return err
	}
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		if err := repo.NewSLA(q).DeleteCalendar(ctx, a.TenantID, id); err != nil {
			if errors.Is(err, repo.ErrSLACalendarNotFound) {
				return fmt.Errorf("sla: calendar not found: %w", ErrNotFound)
			}
			return err
		}
		return s.auditLog(ctx, "sla.calendar.delete", "sla_calendar", id, "calendar removed", nil)
	})
	return err
}

// --- policies ------------------------------------------------------------------

// PolicyInput is the write shape for a policy; minutes are targets in minutes,
// nil meaning "this policy does not track that phase".
type PolicyInput struct {
	Description       string          `json:"description,omitempty"`
	Sort              int             `json:"sort,omitempty"`
	IsActive          *bool           `json:"is_active,omitempty"`
	Conditions        json.RawMessage `json:"conditions,omitempty"`
	Calendar          string          `json:"calendar,omitempty"`
	FirstResponseMins *int            `json:"first_response_minutes,omitempty"`
	FirstFixMins      *int            `json:"first_fix_minutes,omitempty"`
	ResolutionMins    *int            `json:"resolution_minutes,omitempty"`
	WarnPercent       *int            `json:"warn_percent,omitempty"`
	PauseStatuses     []string        `json:"pause_statuses,omitempty"`
	EscalateGroup     string          `json:"escalate_group,omitempty"`
	EscalatePriority  string          `json:"escalate_priority,omitempty"`
}

func (s *Service) ListPolicies(ctx context.Context) ([]repo.SLAPolicyRow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.SLARead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListPolicies(ctx, a.TenantID)
}

func (s *Service) UpsertPolicy(ctx context.Context, name string, in PolicyInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.SLAConfig); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("sla: policy name too short: %w", ErrInvalid)
	}
	conds, err := tickets.ParseConditions(in.Conditions)
	if err != nil {
		return "", fmt.Errorf("sla: %w: %s", ErrInvalid, err)
	}
	if err := tickets.ValidateConditions(conds); err != nil {
		return "", fmt.Errorf("sla: %w: %s", ErrInvalid, err)
	}
	if in.FirstResponseMins == nil && in.FirstFixMins == nil && in.ResolutionMins == nil {
		return "", fmt.Errorf("sla: policy needs at least one target: %w", ErrInvalid)
	}
	for _, m := range []*int{in.FirstResponseMins, in.FirstFixMins, in.ResolutionMins} {
		if m != nil && (*m <= 0 || *m > 366*24*60) {
			return "", fmt.Errorf("sla: target minutes out of range (1…527040): %w", ErrInvalid)
		}
	}
	warn := 75
	if in.WarnPercent != nil {
		warn = *in.WarnPercent
	}
	if warn < 1 || warn > 99 {
		return "", fmt.Errorf("sla: warn_percent must be 1..99: %w", ErrInvalid)
	}
	if in.EscalatePriority != "" && !validPriority(in.EscalatePriority) {
		return "", fmt.Errorf("sla: unknown escalate_priority %q: %w", in.EscalatePriority, ErrInvalid)
	}
	rawConds, _ := json.Marshal(conds)

	var calID *string
	if cal := strings.TrimSpace(in.Calendar); cal != "" {
		row, err := s.repo(ctx).GetCalendarByName(ctx, a.TenantID, cal)
		if err != nil {
			if errors.Is(err, repo.ErrSLACalendarNotFound) {
				return "", fmt.Errorf("sla: unknown calendar %q: %w", cal, ErrInvalid)
			}
			return "", err
		}
		calID = &row.ID
	}
	if err := s.validateEscalateGroup(ctx, a.TenantID, in.EscalateGroup); err != nil {
		return "", err
	}

	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	row := repo.SLAPolicyRow{
		Name: name, Description: in.Description, Sort: in.Sort, IsActive: active,
		Conditions: rawConds, FirstResponseMins: in.FirstResponseMins,
		FirstFixMins: in.FirstFixMins, ResolutionMins: in.ResolutionMins,
		WarnPercent: warn, PauseStatuses: in.PauseStatuses,
		EscalateGroup: in.EscalateGroup, EscalatePriority: in.EscalatePriority,
	}
	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var uerr error
		id, uerr = repo.NewSLA(q).UpsertPolicy(ctx, a.TenantID, row, calID)
		if uerr != nil {
			return uerr
		}
		return s.auditLog(ctx, "sla.policy.upsert", "sla_policy", name, "policy defined or updated", map[string]any{"id": id})
	})
	if err != nil {
		return "", err
	}
	s.refreshAll()
	return id, nil
}

func validPriority(p string) bool {
	switch p {
	case "critical", "high", "medium", "low":
		return true
	}
	return false
}

func (s *Service) validateEscalateGroup(ctx context.Context, tenantID, group string) error {
	if strings.TrimSpace(group) == "" {
		return nil
	}
	ids, err := s.repo(ctx).GroupMemberIDs(ctx, tenantID, group)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return fmt.Errorf("sla: escalate_group %q does not exist or has no members: %w", group, ErrInvalid)
	}
	return nil
}

func (s *Service) DeletePolicy(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.SLAConfig); err != nil {
		return err
	}
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		if err := repo.NewSLA(q).DeletePolicy(ctx, a.TenantID, id); err != nil {
			if errors.Is(err, repo.ErrSLAPolicyNotFound) {
				return fmt.Errorf("sla: policy not found: %w", ErrNotFound)
			}
			return err
		}
		return s.auditLog(ctx, "sla.policy.delete", "sla_policy", id, "policy removed", nil)
	})
	if err != nil {
		return err
	}
	s.refreshAll()
	return nil
}

// --- ticket view + report ---------------------------------------------------------

// TimerView is one timer with live remaining time resolved through its policy's
// calendar — what the UI and MCP show.
type TimerView struct {
	Kind         string     `json:"kind"`
	Policy       string     `json:"policy"`
	TicketNumber string     `json:"ticket_number,omitempty"`
	TicketTitle  string     `json:"ticket_title,omitempty"`
	State        string     `json:"state"`
	TargetMin    int64      `json:"target_minutes"`
	RemainingMin int64      `json:"remaining_minutes"`
	ElapsedPct   int        `json:"elapsed_percent"`
	DueAt        *time.Time `json:"due_at,omitempty"`
	BreachedAt   *time.Time `json:"breached_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	Warned       bool       `json:"warned"`
	Late         bool       `json:"late"`
}

func (s *Service) TicketSLA(ctx context.Context, ticketRef string) ([]TimerView, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.SLARead); err != nil {
		return nil, err
	}
	tkt, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).GetTicket(ctx, a.TenantID, ticketRef, "")
	if err != nil {
		if errors.Is(err, repo.ErrTicketNotFound) {
			return nil, fmt.Errorf("sla: ticket not found: %w", ErrNotFound)
		}
		return nil, err
	}
	rows, err := s.repo(ctx).ListTicketTimers(ctx, a.TenantID, tkt.ID)
	if err != nil {
		return nil, err
	}
	out := make([]TimerView, 0, len(rows))
	for _, t := range rows {
		cal, err := s.calendarByID(ctx, a.TenantID, t.PolicyID)
		if err != nil {
			return nil, err
		}
		out = append(out, s.viewOf(t, cal))
	}
	return out, nil
}

// viewOf turns a stored timer into live numbers. Running timers compute
// remaining from now to due across the calendar; paused timers show the frozen
// budget, which is exactly what a resume will re-anchor from.
func (s *Service) viewOf(t repo.SLATimerRow, cal *Calendar) TimerView {
	v := TimerView{
		Kind: t.Kind, Policy: t.PolicyName, State: t.State,
		TicketNumber: t.TicketNumber, TicketTitle: t.TicketTitle,
		TargetMin: t.TargetMs / 60000, DueAt: t.DueAt, BreachedAt: t.BreachedAt,
		CompletedAt: t.CompletedAt, Warned: t.WarnedAt != nil, Late: t.CompletedLate(),
	}
	var remMs int64
	switch t.State {
	case "completed", "cancelled":
		remMs = 0
	case "paused":
		remMs = t.RemainingMs
	default: // running
		if t.DueAt != nil {
			remMs = cal.Between(s.clock.Now(), *t.DueAt)
		}
	}
	if remMs < 0 {
		remMs = 0
	}
	v.RemainingMin = remMs / 60000
	if t.TargetMs > 0 {
		pct := (t.TargetMs - remMs) * 100 / t.TargetMs
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		v.ElapsedPct = int(pct)
	}
	if t.State == "completed" && t.BreachedAt == nil && t.CompletedAt != nil && t.DueAt != nil && t.CompletedAt.After(*t.DueAt) {
		v.Late = true // finished after the due time even without a worker pass yet
	}
	return v
}

// Timers lists the live board for the dashboard: running timers, breached
// first, with the same calendar-aware remaining computation as a single ticket.
func (s *Service) Timers(ctx context.Context, limit int) ([]TimerView, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.SLARead); err != nil {
		return nil, err
	}
	rows, err := s.repo(ctx).ListRunningTimers(ctx, a.TenantID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]TimerView, 0, len(rows))
	for _, t := range rows {
		cal, err := s.calendarByID(ctx, a.TenantID, t.PolicyID)
		if err != nil {
			return nil, err
		}
		out = append(out, s.viewOf(t, cal))
	}
	return out, nil
}

// Report answers "how are we doing" in one shape for REST and MCP.
type Report struct {
	Since           string              `json:"since"`
	AttainmentPct   float64             `json:"attainment_percent"`
	CompletedOnTime int                 `json:"completed_on_time"`
	CompletedLate   int                 `json:"completed_late"`
	OpenBreached    int                 `json:"open_breached"`
	Running         int                 `json:"running"`
	AtRisk          int                 `json:"at_risk"`
	Aging           map[string]int      `json:"aging"`
	TopReasons      []repo.BreachReason `json:"top_reasons,omitempty"`
}

func (s *Service) Report(ctx context.Context, days int) (*Report, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.SLARead); err != nil {
		return nil, err
	}
	if days <= 0 || days > 365 {
		days = 7
	}
	now := s.clock.Now()
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	rep, err := s.repo(ctx).Attainment(ctx, a.TenantID, since, now)
	if err != nil {
		return nil, err
	}
	reasons, err := s.repo(ctx).BreachReasons(ctx, a.TenantID, since)
	if err != nil {
		return nil, err
	}
	out := &Report{
		Since:           since.Format(time.RFC3339),
		CompletedOnTime: rep.CompletedOnTime,
		CompletedLate:   rep.CompletedLate,
		OpenBreached:    rep.OpenBreached,
		Running:         rep.Running,
		AtRisk:          rep.AtRisk,
		Aging: map[string]int{
			"overdue_lt_1h":   rep.Overdue1h,
			"overdue_1_24h":   rep.Overdue24h,
			"overdue_1d_plus": rep.OverdueMore,
		},
		TopReasons: reasons,
	}
	done := rep.CompletedOnTime + rep.CompletedLate
	if done > 0 {
		out.AttainmentPct = float64(rep.CompletedOnTime) * 100 / float64(done)
	}
	return out, nil
}

// WithAudit installs the governance trail logger (nil-safe at call sites).
func (s *Service) WithAudit(a *audit.Service) *Service { s.auditor = a; return s }

// A failed audit row fails the operation: a silently skipped entry would be
// an invisible gap in the chain, which is exactly what the trail exists to
// prevent.
func (s *Service) auditLog(ctx context.Context, action, entity, entityID, summary string, detail any) error {
	if s.auditor == nil {
		return nil
	}
	return s.auditor.Log(ctx, action, entity, entityID, summary, detail)
}
