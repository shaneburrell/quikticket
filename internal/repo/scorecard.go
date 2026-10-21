package repo

import (
	"context"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ScorecardsOut is the scorecard window envelope.
type ScorecardsOut struct {
	WindowDays int            `json:"window_days"`
	From       string         `json:"from"`
	To         string         `json:"to"`
	Agents     []ScorecardRow `json:"agents"`
}

// ScorecardRoutes: per-agent performance aggregates (Day 14). One wide read
// over tickets/sla_timers/ticket_ratings grouped by assignee — analytics only,
// so it lives beside the other window reads rather than in tickets.go.
type ScorecardRoutes struct{ Q db.Querier }

// NewScorecards builds the scorecard store.
func NewScorecards(q db.Querier) *ScorecardRoutes { return &ScorecardRoutes{Q: q} }

// ScorecardRow is one staff member's numbers over a reporting window. Averages
// are nil when the agent has no qualifying sample (no first response yet,
// nothing resolved in the window) — absence is honest, a fabricated zero is not.
type ScorecardRow struct {
	AgentID              string   `json:"agent_id"`
	AgentName            string   `json:"agent_name"`
	Role                 string   `json:"role"`
	Resolved             int      `json:"resolved_in_window"`
	OpenCount            int      `json:"open_now"`
	AvgFirstResponseMins *float64 `json:"avg_first_response_minutes,omitempty"`
	AvgResolutionMins    *float64 `json:"avg_resolution_minutes,omitempty"`
	SLABreaches          int      `json:"sla_breaches_in_window"`
	CSATAverage          float64  `json:"csat_average"`
	CSATCount            int      `json:"csat_count"`
	MinutesLogged        int      `json:"minutes_logged"`
	BillableMinutes      int      `json:"billable_minutes"`
}

// Scorecards aggregates the window per agent. Only staff who can own work
// (admin/manager/agent) appear, even with zero activity — a scorecard that
// quietly hides idle staff hides the wrong thing. A ticket counts toward its
// current assignee; reassignments move the numbers with the work, which is
// what a manager reviewing the last month expects.
func (r *ScorecardRoutes) Scorecards(ctx context.Context, tenantID string, since time.Time) ([]ScorecardRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email), m.role,
		       COALESCE(tk.resolved, 0), COALESCE(tk.open_now, 0),
		       tk.avg_first_resp, tk.avg_resolve,
		       COALESCE(br.breaches, 0), COALESCE(rt.avg, 0)::float8, COALESCE(rt.cnt, 0),
		       COALESCE(tm.mins, 0), COALESCE(tm.billable_mins, 0)
		FROM users u
		JOIN memberships m ON m.user_id = u.id AND m.tenant_id = $1
		LEFT JOIN (
			SELECT assignee_id AS agent,
			       count(*) FILTER (WHERE resolved_at IS NOT NULL AND resolved_at >= $2) AS resolved,
			       count(*) FILTER (WHERE status NOT IN ('resolved', 'closed'))          AS open_now,
			       avg(EXTRACT(EPOCH FROM (first_response_at - created_at)) / 60.0)
			           FILTER (WHERE first_response_at IS NOT NULL AND created_at >= $2)  AS avg_first_resp,
			       avg(EXTRACT(EPOCH FROM (resolved_at - created_at)) / 60.0)
			           FILTER (WHERE resolved_at IS NOT NULL AND resolved_at >= $2)        AS avg_resolve
			FROM tickets
			WHERE tenant_id = $1 AND assignee_id IS NOT NULL
			GROUP BY assignee_id
		) tk ON tk.agent = u.id
		LEFT JOIN (
			SELECT t.assignee_id AS agent, count(*) AS breaches
			FROM sla_timers s
			JOIN tickets t ON t.id = s.ticket_id
			WHERE t.tenant_id = $1 AND s.breached_at IS NOT NULL AND s.breached_at >= $2
			  AND t.assignee_id IS NOT NULL
			GROUP BY t.assignee_id
		) br ON br.agent = u.id
		LEFT JOIN (
			SELECT t.assignee_id AS agent, avg(r.score)::float8 AS avg, count(*) AS cnt
			FROM ticket_ratings r
			JOIN tickets t ON t.id = r.ticket_id
			WHERE t.tenant_id = $1 AND t.assignee_id IS NOT NULL AND r.created_at >= $2
			GROUP BY t.assignee_id
		) rt ON rt.agent = u.id
		LEFT JOIN (
			SELECT user_id AS agent,
			       COALESCE(sum(minutes), 0)::int AS mins,
			       COALESCE(sum(minutes) FILTER (WHERE billable), 0)::int AS billable_mins
			FROM ticket_time_entries
			WHERE tenant_id = $1 AND created_at >= $2
			GROUP BY user_id
		) tm ON tm.agent = u.id
		WHERE m.tenant_id = $1 AND m.role IN ('admin', 'manager', 'agent')
		ORDER BY COALESCE(tk.resolved, 0) DESC, COALESCE(NULLIF(u.display_name, ''), u.email)`,
		tenantID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScorecardRow
	for rows.Next() {
		var s ScorecardRow
		if err := rows.Scan(&s.AgentID, &s.AgentName, &s.Role, &s.Resolved, &s.OpenCount,
			&s.AvgFirstResponseMins, &s.AvgResolutionMins, &s.SLABreaches,
			&s.CSATAverage, &s.CSATCount, &s.MinutesLogged, &s.BillableMinutes); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
