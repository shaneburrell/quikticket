// Package reports turns the operational tables into the numbers the dashboards
// and scheduled reports need. Every summary is a read-only aggregate behind
// tickets:read_all, so a requester token can never triangulate tenant-wide
// volumes it has no business seeing.
package reports

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"errors"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service answers report questions for the current tenant.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	clock  clock.Clock
}

// New wires the service the same way every domain service is wired.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, clock: clock.Real{}}
}

// WithClock swaps the clock (tests).
func (s *Service) WithClock(c clock.Clock) *Service {
	if c == nil {
		c = clock.Real{}
	}
	s.clock = c
	return s
}

func (s *Service) now() time.Time {
	if s.clock == nil {
		return clock.Real{}.Now()
	}
	return s.clock.Now()
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, fmt.Errorf("reports: no actor on context: %w", authz.ErrDenied{})
	}
	return a, nil
}

// Summary is the one-call dashboard payload.
type Summary struct {
	WindowDays int    `json:"window_days"`
	From       string `json:"from"`
	To         string `json:"to"`

	Tickets repo.TicketWindow `json:"tickets"`
	Backlog map[string]int    `json:"backlog_by_priority"`
	SLA     SLA               `json:"sla"`
	Changes Change            `json:"changes"`
	CSAT    CSAT              `json:"csat"`
}

// SLA attainment over the window: completed timers, breached or not.
type SLA struct {
	Attained  int     `json:"attained"`
	Breached  int     `json:"breached"`
	AttainPct float64 `json:"attainment_pct"`
}

// Change success rate: closed over closed+cancelled. Cancelled is failure on
// purpose — a change killed after work started delivers nothing.
type Change struct {
	Closed     int     `json:"closed"`
	Cancelled  int     `json:"cancelled"`
	SuccessPct float64 `json:"success_pct"`
}

// CSAT is the requester-scored average (1..5).
type CSAT struct {
	Average      float64 `json:"average"`
	Count        int     `json:"count"`
	Distribution []int   `json:"distribution"`
}

// Summary aggregates everything for the current tenant over the last `days`.
func (s *Service) Summary(ctx context.Context, days int) (Summary, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return Summary{}, err
	}
	if err := authz.Require(ctx, authz.TicketsReadAll); err != nil {
		return Summary{}, err
	}
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	to := s.now().UTC()
	from := to.Add(-time.Duration(days) * 24 * time.Hour)
	r := repo.NewRatings(db.QuerierFrom(ctx, s.pool))

	out := Summary{WindowDays: days, From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}
	var errs []error
	if w, err := r.TicketWindow(ctx, a.TenantID, from); err == nil {
		out.Tickets = w
	} else {
		errs = append(errs, err)
	}
	if b, err := r.BacklogByPriority(ctx, a.TenantID); err == nil {
		out.Backlog = b
	} else {
		errs = append(errs, err)
	}
	if sl, err := r.SLAWindow(ctx, a.TenantID, from); err == nil {
		out.SLA = SLA{Attained: sl.Attained, Breached: sl.Breached}
		if tot := sl.Attained + sl.Breached; tot > 0 {
			out.SLA.AttainPct = float64(sl.Attained) * 100 / float64(tot)
		}
	} else {
		errs = append(errs, err)
	}
	if ch, err := r.ChangeWindow(ctx, a.TenantID, from); err == nil {
		out.Changes = Change{Closed: ch.Closed, Cancelled: ch.Cancelled}
		if tot := ch.Closed + ch.Cancelled; tot > 0 {
			out.Changes.SuccessPct = float64(ch.Closed) * 100 / float64(tot)
		}
	} else {
		errs = append(errs, err)
	}
	if avg, count, dist, err := r.OrgRatings(ctx, a.TenantID, from); err == nil {
		out.CSAT = CSAT{Average: avg, Count: count, Distribution: dist[:]}
	} else {
		errs = append(errs, err)
	}
	if out.Backlog == nil {
		out.Backlog = map[string]int{}
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("reports: summary: %w", errors.Join(errs...))
	}
	return out, nil
}
