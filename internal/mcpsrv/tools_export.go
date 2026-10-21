package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	exportsvc "github.com/shaneburrell/quikticket/internal/export"
)

// registerExportTools exposes the whole-tenant data bundle. Same service and
// same tenant:export gate as REST; the returned object is byte-for-byte the
// REST body so "download our data" has one answer in this product.
func registerExportTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "tenant_export",
		Description: "Full tenant data bundle (GDPR / exit portability): members, tickets with comments, " +
			"ratings, activities and attachment metadata, SLA calendars/policies/timers, groups, queues, " +
			"routing rules, on-call shifts, CMDB, assets, contracts, KB, changes with approvals, problems, " +
			"incident declarations, catalog orders, notification prefs, webhooks (signing secrets masked) " +
			"and the inbound mail ledger. Row caps are reported via truncated[]. Requires tenant:export — " +
			"admin only.",
		Annotations: &mcp.ToolAnnotations{Title: "Export tenant data", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, exportsvc.Bundle, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, exportsvc.Bundle{}, err
		}
		bundle, err := deps.Export.Tenant(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), exportsvc.Bundle{}, nil
		}
		return nil, *bundle, nil
	})
}
