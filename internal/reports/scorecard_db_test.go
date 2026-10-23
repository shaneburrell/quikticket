package reports

// Scorecard tests: authz gate, staff-only rows, and honest aggregates over a
// small assigned-ticket set — averages present only where a sample exists.

import (
	"context"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

func TestScorecards(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	e.svc.WithClock(clock.Fixed{T: now})
	ctx := e.as("admin")

	mk := func(title string) string {
		tk, err := e.tickets.Create(ctx, tickets.CreateInput{
			Type: "incident", Title: title, Description: "scorecard fixture", Priority: "medium",
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk.ID
	}

	done := mk("db flapping")
	open := mk("vpn drops")
	// Shape the fixture through direct SQL: assignment plus the response and
	// resolution stamps the transition engine would stamp over time.
	if _, err := e.pool.Exec(context.Background(), `
		UPDATE tickets SET assignee_id = $2,
			first_response_at = created_at + interval '30 minutes',
			resolved_at = created_at + interval '4 hours',
			status = 'resolved'
		WHERE id = $1 AND tenant_id = $3`, done, e.users["agent"], e.tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE tickets SET assignee_id = $2 WHERE id = $1 AND tenant_id = $3`,
		open, e.users["agent"], e.tenantID); err != nil {
		t.Fatal(err)
	}
	r := repo.NewRatings(e.pool)
	if _, err := r.RatingUpsert(context.Background(), e.tenantID, done,
		e.users["requester"], "requester user", 4, "helpful"); err != nil {
		t.Fatal(err)
	}

	out, err := e.svc.Scorecards(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Agents) != 2 {
		t.Fatalf("want admin+agent rows, got %d: %+v", len(out.Agents), out.Agents)
	}
	var agent, admin *repo.ScorecardRow
	for i := range out.Agents {
		switch out.Agents[i].Role {
		case "agent":
			agent = &out.Agents[i]
		case "admin":
			admin = &out.Agents[i]
		}
	}
	if agent == nil || admin == nil {
		t.Fatalf("rows: %+v", out.Agents)
	}
	if agent.Resolved != 1 || agent.OpenCount != 1 {
		t.Fatalf("agent counts: %+v", agent)
	}
	if agent.AvgFirstResponseMins == nil || *agent.AvgFirstResponseMins < 29 || *agent.AvgFirstResponseMins > 31 {
		t.Fatalf("avg first response ≈30m: %v", agent.AvgFirstResponseMins)
	}
	if agent.AvgResolutionMins == nil || *agent.AvgResolutionMins < 235 || *agent.AvgResolutionMins > 245 {
		t.Fatalf("avg resolution ≈240m: %v", agent.AvgResolutionMins)
	}
	if agent.CSATCount != 1 || agent.CSATAverage != 4 {
		t.Fatalf("csat: %+v", agent)
	}
	if agent.SLABreaches != 0 {
		t.Fatalf("no timers here: %+v", agent)
	}
	// Zero sample must stay absent, not a fake zero.
	if admin.AvgFirstResponseMins != nil || admin.AvgResolutionMins != nil || admin.CSATCount != 0 {
		t.Fatalf("admin row must be all-nothing: %+v", admin)
	}

	if _, err := e.svc.Scorecards(e.as("requester"), 30); err == nil {
		t.Fatal("requester must be denied scorecards")
	}
}
