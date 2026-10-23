// Package oncall turns groups' on-call rotations into a schedulable thing:
// concrete dated shifts (with overrides that beat them) per group, a weekly
// expander so a rota is one form instead of a month of clicking, and a
// "who holds the phone right now" answer the routing engine and the UI share.
// The v1 groups.on_call rotation arithmetic stays as the fallback — tenants
// that never open this page keep behaving exactly as before.
package oncall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// ErrInvalid marks a caller mistake (bad times, unknown group, unknown user).
var ErrInvalid = errors.New("oncall: invalid input")

// ErrNotFound marks a missing shift after deletion.
var ErrNotFound = errors.New("oncall: shift not found")

// Service answers on-call questions and owns the shift store. It borrows the
// routing service for group identity — the group is who is on call FOR, and
// routing owns that concept.
type Service struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	logger  *slog.Logger
	groups  *routing.Service
	auditor *audit.Service
	clk     clock.Clock
}

// New wires the service.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, groups *routing.Service) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, groups: groups, clk: clock.Real{}}
}

// groupID resolves a group reference (id or name) to its id.
func (s *Service) groupID(ctx context.Context, ref string) (string, error) {
	d, err := s.groups.GetGroup(ctx, ref)
	if err != nil {
		return "", err
	}
	return d.ID, nil
}

// WithAudit attaches the audit trail; WithClock swaps the clock (tests).
func (s *Service) WithAudit(a *audit.Service) *Service { s.auditor = a; return s }

// WithClock swaps the clock (tests).
func (s *Service) WithClock(c clock.Clock) *Service { s.clk = c; return s }

func (s *Service) now() time.Time {
	if s.clk == nil {
		return clock.Real{}.Now()
	}
	return s.clk.Now()
}

func (s *Service) location(ctx context.Context, tenantID string) *time.Location {
	tz, err := s.repo(ctx).TenantTimezone(ctx, tenantID)
	if err != nil || strings.TrimSpace(tz) == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(strings.TrimSpace(tz))
	if err != nil {
		return time.UTC
	}
	return loc
}

func (s *Service) repo(ctx context.Context) *repo.OncallRoutes {
	return repo.NewOncall(db.QuerierFrom(ctx, s.pool))
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, fmt.Errorf("oncall: no actor on context: %w", authz.ErrDenied{})
	}
	return a, nil
}

func (s *Service) auditLog(ctx context.Context, action, entityID, summary string, detail any) error {
	if s.auditor == nil {
		return nil
	}
	return s.auditor.Log(ctx, action, "oncall_shift", entityID, summary, detail)
}

// --- reads ---------------------------------------------------------------------

// Now answers who is on call for every active group right now. Source is
// override/shift when a shift covers the moment, rotation for the v1
// arithmetic, none otherwise.
func (s *Service) Now(ctx context.Context) ([]repo.OncallNow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	groups, err := s.groups.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]repo.OncallNow, 0, len(groups))
	for _, g := range groups {
		if !g.IsActive {
			continue
		}
		row := repo.OncallNow{GroupID: g.ID, GroupKey: g.Name, GroupName: g.Name}
		sh, ok, err := s.repo(ctx).OnOncallNow(ctx, a.TenantID, g.ID, now)
		if err != nil {
			return nil, err
		}
		switch {
		case ok:
			row.UserID, row.UserName = sh.UserID, sh.UserName
			row.Source = sh.Kind // "schedule" | "override"
			row.EndsAt = sh.EndsAt.Format(time.RFC3339)
		default:
			if uid := routing.CurrentOnCall(g.OnCall, now); uid != "" {
				if name, err := s.repo(ctx).OncallUserByID(ctx, a.TenantID, uid); err == nil {
					row.UserID, row.UserName, row.Source = uid, name, "rotation"
				}
			}
		}
		if row.Source == "" {
			row.Source = "none"
		}
		out = append(out, row)
	}
	return out, nil
}

// List returns shifts overlapping the window; groupRef empty means all groups,
// window defaults to the next fourteen days.
func (s *Service) List(ctx context.Context, groupRef string, from, to time.Time) ([]repo.OncallShift, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	groupID := ""
	if strings.TrimSpace(groupRef) != "" {
		if groupID, err = s.groupID(ctx, groupRef); err != nil {
			return nil, fmt.Errorf("oncall: unknown group: %w", ErrInvalid)
		}
	}
	if to.IsZero() {
		to = s.now().Add(14 * 24 * time.Hour)
	}
	if from.IsZero() {
		from = s.now().Add(-24 * time.Hour)
	}
	if !to.After(from) {
		return nil, fmt.Errorf("oncall: window must move forward: %w", ErrInvalid)
	}
	rows, err := s.repo(ctx).ListOncall(ctx, a.TenantID, groupID, from.UTC(), to.UTC())
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []repo.OncallShift{}
	}
	return rows, nil
}

// --- writes --------------------------------------------------------------------

// ShiftInput creates one shift. Times arrive as RFC3339 from REST and MCP.
type ShiftInput struct {
	Group    string    `json:"group"`
	User     string    `json:"user"` // user id or email
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
	Kind     string    `json:"kind,omitempty"` // schedule (default) | override
	Note     string    `json:"note,omitempty"`
}

// Create schedules one shift.
func (s *Service) Create(ctx context.Context, in ShiftInput) (repo.OncallShift, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.OncallShift{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return repo.OncallShift{}, err
	}
	groupID, err := s.groupID(ctx, in.Group)
	if err != nil {
		return repo.OncallShift{}, fmt.Errorf("oncall: unknown group %q: %w", in.Group, ErrInvalid)
	}
	r := s.repo(ctx)
	userID, _, err := r.ResolveUser(ctx, a.TenantID, in.User)
	if err != nil {
		return repo.OncallShift{}, fmt.Errorf("oncall: unknown user %q: %w", in.User, ErrInvalid)
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "schedule"
	}
	if kind != "schedule" && kind != "override" {
		return repo.OncallShift{}, fmt.Errorf("oncall: kind must be schedule or override: %w", ErrInvalid)
	}
	start, end := in.StartsAt.UTC(), in.EndsAt.UTC()
	if !end.After(start) {
		return repo.OncallShift{}, fmt.Errorf("oncall: shift must end after it starts: %w", ErrInvalid)
	}
	if end.Sub(start) > 30*24*time.Hour {
		return repo.OncallShift{}, fmt.Errorf("oncall: a shift may not exceed 30 days: %w", ErrInvalid)
	}
	var shift repo.OncallShift
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var e error
		shift, e = repo.NewOncall(q).InsertOncall(ctx, a.TenantID, groupID, userID, start, end, kind, strings.TrimSpace(in.Note), a.UserID)
		if e != nil {
			return e
		}
		return s.auditLog(ctx, "oncall.shift.create", shift.ID,
			fmt.Sprintf("%s on call for %s", shift.UserName, groupID), map[string]any{"kind": kind})
	})
	return shift, err
}

// Delete removes a shift.
func (s *Service) Delete(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return err
	}
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		if err := repo.NewOncall(q).DeleteOncall(ctx, a.TenantID, id); err != nil {
			if errors.Is(err, repo.ErrOncallNotFound) {
				return ErrNotFound
			}
			return err
		}
		return s.auditLog(ctx, "oncall.shift.delete", id, "shift removed", nil)
	})
	return err
}

// ExpandInput fans one weekly template out into concrete shifts. Users
// rotate week by week (the classic "one person per week" rota).
type ExpandInput struct {
	Group   string   `json:"group"`
	Weekday string   `json:"weekday"` // mon…sun
	Start   string   `json:"start"`   // HH:MM, UTC
	Hours   int      `json:"hours"`   // shift length
	Weeks   int      `json:"weeks"`   // 1..26
	Users   []string `json:"users"`   // user ids or emails, round-robin
}

// Expand materialises the rota. It deliberately stores plain shifts: the
// schedule you can see is the schedule you get, with no engine to re-decide
// at 03:00 on a Sunday.
func (s *Service) Expand(ctx context.Context, in ExpandInput) ([]repo.OncallShift, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return nil, err
	}
	groupID, err := s.groupID(ctx, in.Group)
	if err != nil {
		return nil, fmt.Errorf("oncall: unknown group %q: %w", in.Group, ErrInvalid)
	}
	if in.Weeks < 1 || in.Weeks > 26 {
		return nil, fmt.Errorf("oncall: weeks must be 1..26: %w", ErrInvalid)
	}
	if in.Hours < 1 || in.Hours > 24*7 {
		return nil, fmt.Errorf("oncall: hours must be 1..168: %w", ErrInvalid)
	}
	weekdays := map[string]time.Weekday{
		"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
		"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
	}
	wd, ok := weekdays[strings.ToLower(strings.TrimSpace(in.Weekday))]
	if !ok {
		return nil, fmt.Errorf("oncall: weekday must be mon…sun: %w", ErrInvalid)
	}
	var hh, mm int
	if _, err := fmt.Sscanf(in.Start, "%d:%d", &hh, &mm); err != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return nil, fmt.Errorf("oncall: start must be HH:MM: %w", ErrInvalid)
	}
	if len(in.Users) == 0 {
		return nil, fmt.Errorf("oncall: at least one user is required: %w", ErrInvalid)
	}
	r := s.repo(ctx)
	ids := make([]string, 0, len(in.Users))
	for _, ref := range in.Users {
		uid, _, err := r.ResolveUser(ctx, a.TenantID, ref)
		if err != nil {
			return nil, fmt.Errorf("oncall: unknown user %q: %w", ref, ErrInvalid)
		}
		ids = append(ids, uid)
	}

	loc := s.location(ctx, a.TenantID)
	now := s.now().In(loc)
	// Next occurrence of the weekday at or after today, in the tenant zone.
	// An empty or unparseable tenants.timezone stays UTC.
	delta := (int(wd) - int(now.Weekday()) + 7) % 7
	first := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, loc).AddDate(0, 0, delta)
	if first.Before(now) {
		first = first.AddDate(0, 0, 7)
	}
	var out []repo.OncallShift
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewOncall(q)
		for w := 0; w < in.Weeks; w++ {
			start := first.AddDate(0, 0, 7*w)
			end := start.Add(time.Duration(in.Hours) * time.Hour)
			uid := ids[w%len(ids)]
			shift, err := r.InsertOncall(ctx, a.TenantID, groupID, uid, start, end, "schedule",
				fmt.Sprintf("weekly rota %s %s", in.Weekday, in.Start), a.UserID)
			if err != nil {
				return err
			}
			out = append(out, shift)
		}
		return s.auditLog(ctx, "oncall.rota.expand", groupID,
			fmt.Sprintf("%d weeks of on-call for %s", in.Weeks, groupID),
			map[string]any{"weekday": in.Weekday, "start": in.Start, "hours": in.Hours, "users": len(ids)})
	})
	return out, err
}
