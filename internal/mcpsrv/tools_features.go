package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/features"
)

// registerFeaturesTools exposes the tenant's feature-flag surface. Same
// service, same gates as REST: reading the state is open to any signed-in
// caller (the UI needs it to hide what is off); toggling is owner-level.
type featuresPayload struct {
	Features []features.View `json:"features"`
}

func registerFeaturesTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "features_list",
		Description: "Per-tenant feature flags with defaults, current state and whether the tenant " +
			"overrode the default. The registry of known flags lives in code; tenants only store " +
			"overrides. Any signed-in caller may read; the state is not secret.",
		Annotations: &mcp.ToolAnnotations{Title: "List feature flags", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, featuresPayload, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, featuresPayload{}, err
		}
		views, err := deps.Features.List(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), featuresPayload{}, nil
		}
		return nil, featuresPayload{Features: views}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "features_set",
		Description: "Toggle a feature flag for the tenant (enabled + optional note). Unknown keys " +
			"are refused — the registry decides what exists, so typos cannot silently rot. Returns " +
			"the full merged flag list. Requires feature:manage.",
		Annotations: &mcp.ToolAnnotations{Title: "Toggle feature flag", DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Key     string `json:"key"`
		Enabled bool   `json:"enabled"`
		Note    string `json:"note,omitempty"`
	}) (*mcp.CallToolResult, featuresPayload, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, featuresPayload{}, err
		}
		if err := deps.Features.Set(c.Context(ctx), in.Key, in.Enabled, in.Note); err != nil {
			return toolErrorOut(errText(err)), featuresPayload{}, nil
		}
		views, err := deps.Features.List(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), featuresPayload{}, nil
		}
		return nil, featuresPayload{Features: views}, nil
	})
}
