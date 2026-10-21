package reports

import (
	"context"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// Scorecards is the per-agent performance view (Day 14): resolution volume,
// responsiveness averages, SLA breaches and requester CSAT over one window,
// for every staff member who can own work. Same permission as the summary —
// these are tenant-wide numbers a requester must never triangulate.
func (s *Service) Scorecards(ctx context.Context, days int) (repo.ScorecardsOut, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.ScorecardsOut{}, err
	}
	if err := authz.Require(ctx, authz.TicketsReadAll); err != nil {
		return repo.ScorecardsOut{}, err
	}
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	to := s.clock().UTC()
	from := to.Add(-time.Duration(days) * 24 * time.Hour)
	r := repo.NewScorecards(db.QuerierFrom(ctx, s.pool))
	rows, err := r.Scorecards(ctx, a.TenantID, from)
	if err != nil {
		return repo.ScorecardsOut{}, err
	}
	if rows == nil {
		rows = []repo.ScorecardRow{}
	}
	return repo.ScorecardsOut{
		WindowDays: days,
		From:       from.Format(time.RFC3339),
		To:         to.Format(time.RFC3339),
		Agents:     rows,
	}, nil
}
