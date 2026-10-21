package mcpsrv

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/imports"
)

// registerImportTools exposes the bulk CSV seam. Same services, same
// permission checks as REST — an agent gets exactly what the UI gets, and
// dry_run means "read my mind before touching my tenant" is a first-class
// answer here too.
func registerImportTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "users_import",
		Description: "Bulk-invite users from CSV (columns: email required; name, role optional, " +
			"role defaults to requester). Rows already in the tenant or already invited are " +
			"skipped; nobody is created without accepting an invite and setting a password. " +
			"Set dry_run to preview per-row verdicts without writing. Requires user:invite.",
		Annotations: &mcp.ToolAnnotations{Title: "Import users from CSV"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		CSV    string `json:"csv"`
		DryRun bool   `json:"dry_run,omitempty"`
	}) (*mcp.CallToolResult, imports.Report, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, imports.Report{}, err
		}
		rep, err := deps.Imports.ImportUsers(c.Context(ctx), strings.NewReader(in.CSV), in.DryRun)
		if err != nil {
			return toolErrorOut(errText(err)), imports.Report{}, nil
		}
		return nil, rep, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "tickets_import",
		Description: "Bulk-create tickets from CSV (columns: title required; type, priority, " +
			"description, requester (member email), category optional). Rows go through the same " +
			"create path the UI uses — workflow, routing and SLA all apply — with source 'import'. " +
			"An unknown requester fails that row alone. Set dry_run to preview. Requires tickets:create.",
		Annotations: &mcp.ToolAnnotations{Title: "Import tickets from CSV"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		CSV    string `json:"csv"`
		DryRun bool   `json:"dry_run,omitempty"`
	}) (*mcp.CallToolResult, imports.Report, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, imports.Report{}, err
		}
		rep, err := deps.Imports.ImportTickets(c.Context(ctx), strings.NewReader(in.CSV), in.DryRun)
		if err != nil {
			return toolErrorOut(errText(err)), imports.Report{}, nil
		}
		return nil, rep, nil
	})
}
