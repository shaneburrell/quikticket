package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/onboarding"
)

// registerOnboardingTools answers the wizard's question for agents too:
// "what is still unset up in this tenant?" Same service, same user:invite
// gate, counts only — an agent orienting itself in a fresh tenant gets
// exactly the checklist the human wizard renders.
func registerOnboardingTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "onboarding_status",
		Description: "Live setup checklist for the tenant (invites sent, routing groups, " +
			"SLA calendars/policies, catalog, KB, on-call) with per-item done flags and " +
			"routes. Derived from counts on every call, so it cannot go stale. " +
			"Requires user:invite.",
		Annotations: &mcp.ToolAnnotations{Title: "Onboarding checklist", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, onboarding.Status, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, onboarding.Status{}, err
		}
		st, err := deps.Onboarding.Status(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), onboarding.Status{}, nil
		}
		return nil, *st, nil
	})
}
