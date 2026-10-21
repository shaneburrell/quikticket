package repo

import (
	"context"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// RatingRoutes: CSAT ratings plus the read-side aggregates the reports page
// reads. Kept out of tickets.go because these queries never run inside a
// ticket mutation — they are analytics reads over whole windows.
type RatingRoutes struct{ Q db.Querier }

// NewRatings builds the ratings/report store.
func NewRatings(q db.Querier) *RatingRoutes { return &RatingRoutes{Q: q} }

// Rating is one user's score on one ticket.
type Rating struct {
	ID        string    `json:"id"`
	RaterID   string    `json:"rater_id"`
	RaterName string    `json:"rater_name"`
	Score     int       `json:"score"`
	Comment   string    `json:"comment"`
	CreatedAt time.Time `json:"created_at"`
}

// RatingUpsert stores (or replaces) one user's rating of a ticket. The UNIQUE
// (ticket_id, rater_id) index makes re-rating an update, not a second row.
func (r *RatingRoutes) RatingUpsert(ctx context.Context, tenantID, ticketID, raterID, raterName string, score int, comment string) (Rating, error) {
	var out Rating
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_ratings (tenant_id, ticket_id, rater_id, rater_name, score, comment)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (ticket_id, rater_id) DO UPDATE
		SET score = EXCLUDED.score, comment = EXCLUDED.comment, updated_at = clock_timestamp()
		RETURNING id::text, rater_id::text, rater_name, score, comment, created_at`,
		tenantID, ticketID, raterID, raterName, score, comment).
		Scan(&out.ID, &out.RaterID, &out.RaterName, &out.Score, &out.Comment, &out.CreatedAt)
	return out, err
}

// RatingBy returns one rater's rating of a ticket (pgx.ErrNoRows if none).
func (r *RatingRoutes) RatingBy(ctx context.Context, tenantID, ticketID, raterID string) (Rating, error) {
	var out Rating
	err := r.Q.QueryRow(ctx, `
		SELECT id::text, rater_id::text, rater_name, score, comment, created_at
		FROM ticket_ratings WHERE tenant_id=$1 AND ticket_id=$2 AND rater_id=$3`,
		tenantID, ticketID, raterID).
		Scan(&out.ID, &out.RaterID, &out.RaterName, &out.Score, &out.Comment, &out.CreatedAt)
	return out, err
}

// TicketRatingSummary is the average score shown on a ticket's CSAT card.
func (r *RatingRoutes) TicketRatingSummary(ctx context.Context, tenantID, ticketID string) (avg float64, count int, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT COALESCE(avg(score), 0)::float8, count(*)::int
		FROM ticket_ratings WHERE tenant_id=$1 AND ticket_id=$2`,
		tenantID, ticketID).Scan(&avg, &count)
	return
}

// OrgRatings aggregates CSAT over a window: average, volume, and the 1..5
// distribution (index 0 = one star).
func (r *RatingRoutes) OrgRatings(ctx context.Context, tenantID string, since time.Time) (avg float64, count int, dist [5]int, err error) {
	if err = r.Q.QueryRow(ctx, `
		SELECT COALESCE(avg(score), 0)::float8, count(*)::int
		FROM ticket_ratings WHERE tenant_id=$1 AND created_at >= $2`,
		tenantID, since).Scan(&avg, &count); err != nil {
		return
	}
	rows, err := r.Q.Query(ctx, `
		SELECT score, count(*)::int FROM ticket_ratings
		WHERE tenant_id=$1 AND created_at >= $2 GROUP BY score`, tenantID, since)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var s, n int
		if err = rows.Scan(&s, &n); err != nil {
			return
		}
		if s >= 1 && s <= 5 {
			dist[s-1] = n
		}
	}
	err = rows.Err()
	return
}

// TicketWindow counts is the reports building block over tickets: creation and
// resolution volume in the window, mean first response minutes, and the live
// backlog (statuses in the open/pending categories) by priority.
type TicketWindow struct {
	Created       int     `json:"created"`
	Resolved      int     `json:"resolved"`
	AvgFirstRespM float64 `json:"avg_first_response_minutes"`
	Backlog       int     `json:"backlog"`
}

func (r *RatingRoutes) TicketWindow(ctx context.Context, tenantID string, since time.Time) (TicketWindow, error) {
	var w TicketWindow
	err := r.Q.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE t.created_at >= $2)::int,
			count(*) FILTER (WHERE t.resolved_at IS NOT NULL AND t.resolved_at >= $2)::int,
			COALESCE(avg(EXTRACT(EPOCH FROM (t.first_response_at - t.created_at)) / 60.0)
				FILTER (WHERE t.first_response_at IS NOT NULL AND t.created_at >= $2), 0)::float8,
			count(*) FILTER (WHERE ts.category IN ('open', 'pending'))::int
		FROM tickets t
		JOIN ticket_statuses ts
		  ON ts.ticket_type_id = t.ticket_type_id AND ts.name = t.status AND ts.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1`,
		tenantID, since).Scan(&w.Created, &w.Resolved, &w.AvgFirstRespM, &w.Backlog)
	return w, err
}

// BacklogByPriority is the aging chart's bar set: open+pending counts per priority.
func (r *RatingRoutes) BacklogByPriority(ctx context.Context, tenantID string) (map[string]int, error) {
	out := map[string]int{}
	rows, err := r.Q.Query(ctx, `
		SELECT t.priority, count(*)::int
		FROM tickets t
		JOIN ticket_statuses ts
		  ON ts.ticket_type_id = t.ticket_type_id AND ts.name = t.status AND ts.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 AND ts.category IN ('open', 'pending')
		GROUP BY t.priority`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}

// SLAWindow counts completed timers in the window, split by whether completion
// met the contractual due time.
type SLAWindow struct {
	Attained int `json:"attained"`
	Breached int `json:"breached"`
}

func (r *RatingRoutes) SLAWindow(ctx context.Context, tenantID string, since time.Time) (SLAWindow, error) {
	var s SLAWindow
	err := r.Q.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE due_at IS NOT NULL AND completed_at <= due_at)::int,
			count(*) FILTER (WHERE due_at IS NOT NULL AND completed_at > due_at)::int
		FROM sla_timers
		WHERE tenant_id = $1 AND state = 'completed' AND completed_at IS NOT NULL AND completed_at >= $2`,
		tenantID, since).Scan(&s.Attained, &s.Breached)
	return s, err
}

// ChangeWindow is the change success rate's raw material: terminal changes in
// the window, closed versus cancelled.
type ChangeWindow struct {
	Closed    int `json:"closed"`
	Cancelled int `json:"cancelled"`
}

func (r *RatingRoutes) ChangeWindow(ctx context.Context, tenantID string, since time.Time) (ChangeWindow, error) {
	var c ChangeWindow
	err := r.Q.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE state = 'closed')::int,
			count(*) FILTER (WHERE state = 'cancelled')::int
		FROM changes
		WHERE tenant_id = $1 AND state IN ('closed', 'cancelled') AND updated_at >= $2`,
		tenantID, since).Scan(&c.Closed, &c.Cancelled)
	return c, err
}
