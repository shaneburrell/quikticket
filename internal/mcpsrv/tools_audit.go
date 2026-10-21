package mcpsrv

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// registerAuditTools is the Day-11 governance parity pair: an agent with
// audit:read can page the tamper-evident trail and re-verify the hash chain,
// exactly what the REST /audit endpoints do — same service, same authz.

// auditEntryView converts a trail row for the MCP boundary: Detail is raw
// jsonb on the repo type, which the SDK's output schema would validate as
// null|array. Decode it into a plain value instead (the toRuleView lesson).
type auditEntryView struct {
	Seq        int64  `json:"seq"`
	OccurredAt string `json:"occurred_at"`
	ActorName  string `json:"actor_name"`
	ActorID    string `json:"actor_id,omitempty"`
	Action     string `json:"action"`
	Entity     string `json:"entity"`
	EntityID   string `json:"entity_id"`
	Summary    string `json:"summary"`
	Detail     any    `json:"detail"`
	RowHash    string `json:"row_hash"`
	PrevHash   string `json:"prev_hash,omitempty"`
}

func toAuditView(e repo.AuditEntry) auditEntryView {
	var detail any = map[string]any{}
	if len(e.Detail) > 0 {
		_ = json.Unmarshal(e.Detail, &detail)
	}
	return auditEntryView{
		Seq: e.Seq, OccurredAt: e.OccurredAt.UTC().Format(time.RFC3339Nano),
		ActorName: e.ActorName, ActorID: e.ActorID,
		Action: e.Action, Entity: e.Entity, EntityID: e.EntityID,
		Summary: e.Summary, Detail: detail,
		RowHash: e.RowHash, PrevHash: e.PrevHash,
	}
}

func registerAuditTools(s *mcp.Server, deps Deps) {
	if deps.Audit == nil {
		return
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "audit_search",
		Description: "Page the tamper-evident audit trail newest-first, filterable by actor id, " +
			"entity, entity_id, action, and RFC3339 from/to window. Pass next_cursor back to continue. " +
			"Requires audit:read (managers and up).",
		Annotations: &mcp.ToolAnnotations{Title: "Search audit trail", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Actor    string `json:"actor,omitempty"`
		Entity   string `json:"entity,omitempty"`
		EntityID string `json:"entity_id,omitempty"`
		Action   string `json:"action,omitempty"`
		From     string `json:"from,omitempty"`
		To       string `json:"to,omitempty"`
		Limit    int    `json:"limit,omitempty"`
		Cursor   string `json:"cursor,omitempty"`
	}) (*mcp.CallToolResult, auditSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, auditSearchOut{}, err
		}
		q := audit.Query{ActorID: in.Actor, Entity: in.Entity, EntityID: in.EntityID,
			Action: in.Action, Limit: in.Limit, Cursor: in.Cursor}
		for raw, dst := range map[string]**time.Time{in.From: &q.From, in.To: &q.To} {
			if raw != "" {
				t, err := time.Parse(time.RFC3339, raw)
				if err != nil {
					return toolErrorOut("'from' and 'to' must be RFC3339"), auditSearchOut{}, nil
				}
				tt := t
				*dst = &tt
			}
		}
		entries, next, err := deps.Audit.List(c.Context(ctx), q)
		if err != nil {
			return toolErrorOut(errText(err)), auditSearchOut{}, nil
		}
		out := auditSearchOut{NextCursor: next, Entries: []auditEntryView{}}
		for _, e := range entries {
			out.Entries = append(out.Entries, toAuditView(e))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "audit_verify",
		Description: "Recompute the tenant's entire audit hash chain and report whether it is intact " +
			"(valid=true), including reconciliation against retention purges. Any edited or removed " +
			"history surfaces as valid=false with the first bad seq. Requires audit:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Verify audit chain", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, audit.VerifyReport, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, audit.VerifyReport{}, err
		}
		rep, err := deps.Audit.Verify(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), audit.VerifyReport{}, nil
		}
		return nil, rep, nil
	})
}

type auditSearchOut struct {
	Entries    []auditEntryView `json:"entries"`
	NextCursor string           `json:"next_cursor,omitempty"`
}
