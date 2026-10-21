package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/repo"
)

type emailIngestionsOut struct {
	Ingestions []repo.EmailIngestion `json:"ingestions"`
}

// registerEmailInTools exposes the inbound e-mail ledger — the audit answer
// to "the mail I sent, where did it go". Rides tickets:read_all like the
// other staff-wide reads; the mail gateway itself (the poller) is worker
// plumbing with no user-facing verb to mirror.
func registerEmailInTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "email_ingestions",
		Description: "Newest inbound e-mail ledger rows: sender, subject, status " +
			"(claimed|created|failed), the ticket each message became, and the failure " +
			"reason for failed ones. Requires tickets:read_all (staff).",
		Annotations: &mcp.ToolAnnotations{Title: "Inbound e-mail ledger", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Limit int `json:"limit,omitempty"`
	}) (*mcp.CallToolResult, emailIngestionsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, emailIngestionsOut{}, err
		}
		rows, err := deps.EmailIn.ListIngestions(c.Context(ctx), in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), emailIngestionsOut{}, nil
		}
		if rows == nil {
			rows = []repo.EmailIngestion{}
		}
		return nil, emailIngestionsOut{Ingestions: rows}, nil
	})
}
