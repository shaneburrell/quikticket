package mcpsrv

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/reports"
)

// registerReportTools ships the two Day-10 additions that REST got the same
// day: CSAT rating and the one-call dashboard summary. Same services, same
// authz — an agent rates tickets under exactly the requester rule humans hit.
func registerReportTools(s *mcp.Server, deps Deps) {
	if deps.Tickets != nil {
		type ratingOut struct {
			Score     int    `json:"score"`
			Comment   string `json:"comment"`
			CreatedAt string `json:"created_at"`
		}
		mcp.AddTool(s, &mcp.Tool{
			Name: "ticket_rate",
			Description: "Rate a ticket 1..5 (CSAT). Only the requester who opened it — " +
				"or an admin — may rate; re-rating replaces the earlier score. Requires tickets:read.",
			Annotations: &mcp.ToolAnnotations{Title: "Rate ticket", IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
			Ticket  string `json:"ticket"`
			Score   int    `json:"score"`
			Comment string `json:"comment,omitempty"`
		}) (*mcp.CallToolResult, ratingOut, error) {
			c, err := deps.caller(ctx, req)
			if err != nil {
				return nil, ratingOut{}, err
			}
			rating, err := deps.Tickets.Rate(c.Context(ctx), in.Ticket, in.Score, in.Comment)
			if err != nil {
				return toolErrorOut(errText(err)), ratingOut{}, nil
			}
			return nil, ratingOut{
				Score: rating.Score, Comment: rating.Comment,
				CreatedAt: rating.CreatedAt.Format(time.RFC3339),
			}, nil
		})
	}

	if deps.Reports != nil {
		mcp.AddTool(s, &mcp.Tool{
			Name: "reports_summary",
			Description: "Tenant dashboard rollup for the last N days (default 30): ticket volume, " +
				"backlog by priority, SLA attainment, change success rate, CSAT. Requires tickets:read_all (staff).",
			Annotations: &mcp.ToolAnnotations{Title: "Reports summary", ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
			Days int `json:"days,omitempty"`
		}) (*mcp.CallToolResult, reports.Summary, error) {
			c, err := deps.caller(ctx, req)
			if err != nil {
				return nil, reports.Summary{}, err
			}
			sum, err := deps.Reports.Summary(c.Context(ctx), in.Days)
			if err != nil {
				return toolErrorOut(errText(err)), reports.Summary{}, nil
			}
			return nil, sum, nil
		})

		mcp.AddTool(s, &mcp.Tool{
			Name: "reports_scorecards",
			Description: "Per-agent performance scorecards for the last N days (default 30): " +
				"tickets resolved, open load, average first-response and resolution minutes, SLA " +
				"breaches and requester CSAT — one row per staff member who can own work. " +
				"Missing averages mean no sample, not zero. Requires tickets:read_all (staff).",
			Annotations: &mcp.ToolAnnotations{Title: "Agent scorecards", ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
			Days int `json:"days,omitempty"`
		}) (*mcp.CallToolResult, repo.ScorecardsOut, error) {
			c, err := deps.caller(ctx, req)
			if err != nil {
				return nil, repo.ScorecardsOut{}, err
			}
			out, err := deps.Reports.Scorecards(c.Context(ctx), in.Days)
			if err != nil {
				return toolErrorOut(errText(err)), repo.ScorecardsOut{}, nil
			}
			return nil, out, nil
		})
	}
}
