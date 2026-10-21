package tickets

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// CSAT: the requester scores the service, not the agent. Only the person who
// opened the ticket (or an admin, for demo/QA paths) may rate; staff with
// tickets:update can still read the numbers. Re-rating replaces the earlier
// score — the impression after a fix-forward is the honest one.

// ErrNotRater is returned when the caller is not allowed to rate the ticket.
var ErrNotRater = errors.New("tickets: only the requester can rate this ticket")

// Rate stores the caller's score (1..5) for a ticket.
func (s *Service) Rate(ctx context.Context, idOrNumber string, score int, comment string) (repo.Rating, error) {
	if score < 1 || score > 5 {
		return repo.Rating{}, fmt.Errorf("%w: score must be 1..5", ErrInvalid)
	}
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Rating{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.Rating{}, err
	}
	// Visibility doubles as the ownership gate: requesters only see their own,
	// so a requester rating someone else's ticket never resolves. Admins are
	// the documented exception (they manage the tenant, and demos need one).
	viewer := ""
	if OwnOnlyFor(a, g) {
		viewer = a.UserID
	}
	t, err := s.repo(ctx).GetTicket(ctx, a.TenantID, idOrNumber, viewer)
	if err != nil {
		return repo.Rating{}, err
	}
	if (t.RequesterID == nil || *t.RequesterID != a.UserID) && a.Role != tenant.RoleAdmin {
		return repo.Rating{}, ErrNotRater
	}
	return s.ratings(ctx).RatingUpsert(ctx, a.TenantID, t.ID, a.UserID, a.Name, score, comment)
}

// RatingView is what the ticket page shows: the caller's own score plus the
// aggregate every staff member can see.
type RatingView struct {
	Your  *repo.Rating `json:"your"`
	Avg   float64      `json:"average"`
	Count int          `json:"count"`
}

// GetRating returns the caller's rating (if any) and the ticket's average.
func (s *Service) GetRating(ctx context.Context, idOrNumber string) (RatingView, error) {
	var out RatingView
	a, g, err := actorFrom(ctx)
	if err != nil {
		return out, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return out, err
	}
	viewer := ""
	if OwnOnlyFor(a, g) {
		viewer = a.UserID
	}
	t, err := s.repo(ctx).GetTicket(ctx, a.TenantID, idOrNumber, viewer)
	if err != nil {
		return out, err
	}
	r := s.ratings(ctx)
	avg, count, err := r.TicketRatingSummary(ctx, a.TenantID, t.ID)
	if err != nil {
		return out, err
	}
	out.Avg, out.Count = avg, count
	if mine, err := r.RatingBy(ctx, a.TenantID, t.ID, a.UserID); err == nil {
		out.Your = &mine
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return out, nil
}

func (s *Service) ratings(ctx context.Context) *repo.RatingRoutes {
	return repo.NewRatings(db.QuerierFrom(ctx, s.pool))
}
