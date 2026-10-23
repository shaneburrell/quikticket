package mcpsrv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// toolPermissions maps each MCP tool to the permission its backing service
// requires. tools/list drops anything the caller's grant cannot cover, so an
// agent reading the tool surface sees exactly what its token can do instead
// of discovering boundaries by failing.
//
// The map is deliberately a LOWER bound: where a service layers more than one
// check (change approve/reject need ChangeRead plus candidacy; bulk update also
// needs per-row rights), the map lists only what EVERY successful call needs.
// Too loose just means a call still fails at execution like it always did;
// too strict would hide a tool the caller could actually use — an MCP/REST
// parity break, which is the one thing this filter must never do.
//
// A tool must appear here or in personalTools. Unknown tools fail closed:
// forgetting to classify a newly added tool must never make it public.
var toolPermissions = map[string]string{
	// tickets
	"ticket_schema":              authz.TicketsRead,
	"workflow_status_add":        authz.AdminAll,
	"workflow_field_add":         authz.AdminAll,
	"workflow_transition_add":    authz.AdminAll,
	"workflow_status_delete":     authz.AdminAll,
	"workflow_field_delete":      authz.AdminAll,
	"workflow_transition_delete": authz.AdminAll,
	"saved_views_list":           authz.TicketsRead,
	"saved_view_save":            authz.TicketsRead,
	"saved_view_delete":          authz.TicketsRead,
	"tickets_search":             authz.TicketsRead,
	"ticket_get":                 authz.TicketsRead,
	"tickets_my_queue":           authz.TicketsRead,
	"ticket_create":              authz.TicketsCreate,
	"ticket_update":              authz.TicketsUpdate,
	// Requesters comment (tickets:read). The service still refuses internal notes
	// without tickets:assign.
	"ticket_comment_add": authz.TicketsRead,
	// Bulk has no single gate: status rows need the transition permission and
	// field rows need tickets:update. tickets:read is the lower bound every
	// caller who can see a ticket already has; per-row checks stay in the service.
	"ticket_bulk_update": authz.TicketsRead,
	// Merge's route gate is tickets:update. The service also requires
	// tickets:transition; that second check is not weakened here.
	"ticket_merge":            authz.TicketsUpdate,
	"macros_list":             authz.TicketsAssign,
	"macro_upsert":            authz.TicketsAssign,
	"macro_delete":            authz.TicketsAssign,
	"ticket_apply_macro":      authz.TicketsAssign,
	"ticket_checklist_list":   authz.TicketsRead,
	"ticket_checklist_upsert": authz.TicketsUpdate,
	"ticket_checklist_toggle": authz.TicketsUpdate,
	"ticket_time_log":         authz.TicketsAssign,
	"ticket_time_list":        authz.TicketsAssign,
	"presence_heartbeat":      authz.TicketsRead,
	"ticket_transition":       authz.TicketsTransition,
	"tickets_import":          authz.TicketsCreate,
	"users_import":            authz.UserInvite,
	"tenant_export":           authz.TenantExport,
	"onboarding_status":       authz.UserInvite,
	"features_set":            authz.FeatureManage,
	"ticket_rate":             authz.TicketsRead,
	"reports_summary":         authz.TicketsReadAll,
	"oncall_now":              authz.RoutingRead,
	"oncall_shift_create":     authz.RoutingManage,
	"oncall_shift_delete":     authz.RoutingManage,
	"oncall_rota_expand":      authz.RoutingManage,
	"reports_scorecards":      authz.TicketsReadAll,
	"email_ingestions":        authz.TicketsReadAll,
	"audit_search":            authz.AuditRead,
	"audit_verify":            authz.AuditRead,
	// routing & queues
	"groups_list":        authz.RoutingRead,
	"queues_list":        authz.RoutingRead,
	"routing_rules_list": authz.RoutingRead,
	"routing_simulate":   authz.RoutingRead,
	"ticket_explain":     authz.TicketsRead,
	"automations_list":   authz.RoutingRead,
	"automation_upsert":  authz.RoutingManage,
	"automation_delete":  authz.RoutingManage,
	// Inbox search is Tickets.Search (tickets:read), not the routing catalogue.
	"queue_my_inbox":       authz.TicketsRead,
	"routing_rules_upsert": authz.RoutingManage,
	"routing_rules_delete": authz.RoutingManage,
	// SLA
	"sla_status":          authz.SLARead,
	"sla_report":          authz.SLARead,
	"sla_policies_list":   authz.SLARead,
	"sla_calendars_list":  authz.SLARead,
	"sla_calendar_upsert": authz.SLAConfig,
	"sla_calendar_delete": authz.SLAConfig,
	"sla_policies_upsert": authz.SLAConfig,
	"sla_policies_delete": authz.SLAConfig,
	// CMDB
	"cmdb_search":          authz.CMDBRead,
	"cmdb_types_list":      authz.CMDBRead,
	"ci_get":               authz.CMDBRead,
	"ci_impact_analysis":   authz.CMDBRead,
	"assets_search":        authz.CMDBRead,
	"asset_custody_list":   authz.CMDBRead,
	"contracts_list":       authz.CMDBRead,
	"licenses_list":        authz.CMDBRead,
	"service_map":          authz.CMDBRead,
	"ci_create_or_update":  authz.CMDBWrite,
	"ci_merge":             authz.CMDBWrite,
	"ci_relationships_add": authz.CMDBWrite,
	"cmdb_type_upsert":     authz.CMDBWrite,
	"asset_upsert":         authz.CMDBWrite,
	"asset_checkout":       authz.CMDBWrite,
	"asset_checkin":        authz.CMDBWrite,
	"contract_upsert":      authz.CMDBWrite,
	"license_upsert":       authz.CMDBWrite,
	"discovery_submit":     authz.CMDBSync,
	// change — approve/reject are candidate-gated, same as REST (ChangeRead)
	"change_search":        authz.ChangeRead,
	"change_get":           authz.ChangeRead,
	"change_models_list":   authz.ChangeRead,
	"change_conflicts":     authz.ChangeRead,
	"change_approve":       authz.ChangeRead,
	"change_freezes_list":  authz.ChangeRead,
	"change_freeze_upsert": authz.ChangeApprove,
	"change_freeze_delete": authz.ChangeApprove,
	// problems + major incidents (Day 14)
	"problem_search":             authz.ProblemRead,
	"problem_get":                authz.ProblemRead,
	"problem_create":             authz.ProblemWrite,
	"problem_update":             authz.ProblemWrite,
	"problem_transition":         authz.ProblemWrite,
	"problem_add_why":            authz.ProblemWrite,
	"problem_set_fishbone":       authz.ProblemWrite,
	"problem_link_ticket":        authz.ProblemWrite,
	"problem_unlink_ticket":      authz.ProblemWrite,
	"problem_attach_known_error": authz.ProblemWrite,
	"incident_list":              authz.ProblemRead,
	"incident_get":               authz.ProblemRead,
	"incident_declare":           authz.IncidentManage,
	"incident_post_comm":         authz.IncidentManage,
	"incident_resolve":           authz.IncidentManage,
	"incident_complete_pir":      authz.IncidentManage,
	"incident_mark_affected":     authz.TicketsRead,
	"service_status_list":        authz.TicketsRead,
	"alerts_list":                authz.ProblemRead,
	"alert_ingest":               authz.ProblemWrite,
	"alert_acknowledge":          authz.ProblemWrite,
	"change_reject":              authz.ChangeRead,
	"change_transition":          authz.ChangeCreate,
	"change_schedule":            authz.ChangeCreate,
	"change_create":              authz.ChangeCreate,
	"change_submit_for_approval": authz.ChangeCreate,
	// catalog — approve/reject are candidate-gated (CatalogRead)
	"catalog_list":         authz.CatalogRead,
	"catalog_order_get":    authz.CatalogRead,
	"catalog_orders":       authz.CatalogRead,
	"catalog_approve":      authz.CatalogRead,
	"catalog_reject":       authz.CatalogRead,
	"catalog_order":        authz.CatalogOrder,
	"catalog_cancel_order": authz.CatalogOrder,
	// knowledge base
	"kb_search":  authz.KBRead,
	"kb_get":     authz.KBRead,
	"kb_suggest": authz.KBRead,
	"kb_upsert":  authz.KBWrite,
	"kb_space":   authz.KBWrite,
	// lower bound: submit/send-back need only kb:write; approve/publish need
	// kb:publish and are enforced by kb.Service.Transition (a kb:write agent
	// legitimately uses this tool to submit an article for review).
	"kb_publish": authz.KBWrite,
	// AI — triage/similarity/summary read a ticket, so they ride tickets:read
	"ai_triage":          authz.TicketsRead,
	"ai_similar_tickets": authz.TicketsRead,
	"ai_summarize":       authz.TicketsRead,
}

// personalTools are intentionally permission-unscoped. They are either
// metadata or operate only on the authenticated caller's own state; their
// handlers and services still require identity and enforce ownership.
var personalTools = map[string]struct{}{
	"server_info":                  {},
	"whoami":                       {},
	"permissions_check":            {},
	"profile_update":               {},
	"password_change":              {},
	"ticket_withdraw":              {},
	"approvals_pending":            {},
	"notifications_list":           {},
	"notifications_mark_read":      {},
	"notification_preferences_get": {},
	"notification_preferences_set": {},
	"features_list":                {},
	"ai_status":                    {},
}

// bearerFromRequest pulls the Authorization header out of whichever concrete
// request the SDK handed the middleware. Every ServerRequest[P] carries the
// HTTP headers in Extra; stdio sessions carry none (identity comes from
// StaticIdentity instead, resolved before this is consulted).
func bearerFromRequest(req mcp.Request) string {
	var extra *mcp.RequestExtra
	switch r := req.(type) {
	case *mcp.CallToolRequest:
		extra = r.Extra
	case *mcp.ListToolsRequest:
		extra = r.Extra
	case *mcp.ListResourcesRequest:
		extra = r.Extra
	case *mcp.ReadResourceRequest:
		extra = r.Extra
	case *mcp.ListPromptsRequest:
		extra = r.Extra
	case *mcp.GetPromptRequest:
		extra = r.Extra
	}
	if extra == nil || extra.Header == nil {
		return ""
	}
	return bearerFrom(http.Header(extra.Header))
}

// identityBearer resolves an Identity from a raw bearer (or the stdio static
// identity). identity() delegates here after extracting the header.
func (d Deps) identityBearer(ctx context.Context, bearer string) (Identity, error) {
	if d.StaticIdentity != nil {
		return *d.StaticIdentity, nil
	}
	if bearer == "" {
		return Identity{}, errNoToken
	}
	if d.Resolve == nil {
		return Identity{}, errNoResolver
	}
	return d.Resolve(ctx, bearer)
}

// Same messages the tool-level identity resolution has always returned, so
// clients that pattern-match keep working.
var (
	errNoToken    = errors.New("no token supplied")
	errNoResolver = errors.New("identity resolution is not configured")
)

// installGuards wires tools/list filtering, tools/call permission enforcement,
// and a per-call audit of tools/call into mcp_tool_calls. The list filter is
// not the authorization boundary: tools/call denies a token that lacks the
// mapped permission even when the caller already knows the tool name. Service
// checks still run after the guard and are not weakened by it.
func installGuards(d Deps, s *mcp.Server) {
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				bearer := bearerFromRequest(req)
				if bearer != "" {
					if _, err := d.identityBearer(ctx, bearer); err != nil {
						// A presented token that is invalid or revoked must not
						// receive the admin catalogue.
						return nil, fmt.Errorf("unauthorized")
					}
				}
				res, err := next(ctx, method, req)
				if err != nil {
					return res, err
				}
				ltr, ok := res.(*mcp.ListToolsResult)
				if !ok || len(ltr.Tools) == 0 {
					return res, nil
				}
				// No bearer: dev mode shows the full surface; calls still refuse.
				if bearer == "" && d.StaticIdentity == nil {
					return res, nil
				}
				id, err := d.identityBearer(ctx, bearer)
				if err != nil {
					return nil, fmt.Errorf("unauthorized")
				}
				kept := ltr.Tools[:0]
				for _, tool := range ltr.Tools {
					perm, protected := toolPermissions[tool.Name]
					_, personal := personalTools[tool.Name]
					if personal || protected && id.Grant.Allows(perm) {
						kept = append(kept, tool)
					}
				}
				ltr.Tools = kept
				return res, nil

			case "tools/call":
				tool := "?"
				if ctr, ok := req.(*mcp.CallToolRequest); ok && ctr.Params != nil {
					tool = ctr.Params.Name
				}
				start := time.Now()
				if denied := d.denyToolCall(ctx, req, tool); denied != nil {
					d.auditToolCall(ctx, req, tool, start, denied, nil)
					return denied, nil
				}
				res, callErr := next(ctx, method, req)
				d.auditToolCall(ctx, req, tool, start, res, callErr)
				return res, callErr
			}
			return next(ctx, method, req)
		}
	})
}

// denyToolCall enforces toolPermissions on tools/call. Personal tools and
// anonymous dev sessions fall through to the handler. A resolved identity that
// lacks the mapped permission (or calls an unclassified tool) is denied here,
// before the handler runs.
func (d Deps) denyToolCall(ctx context.Context, req mcp.Request, tool string) *mcp.CallToolResult {
	if _, personal := personalTools[tool]; personal {
		return nil
	}
	id, err := d.identityBearer(ctx, bearerFromRequest(req))
	if err != nil {
		// No resolvable identity: the handler reports "no token" / anonymous.
		return nil
	}
	perm, ok := toolPermissions[tool]
	if !ok {
		return toolErrorOut("permission denied: tool is not available to this token")
	}
	if !id.Grant.Allows(perm) {
		return toolErrorOut("permission denied: requires " + perm)
	}
	return nil
}

func (d Deps) auditToolCall(ctx context.Context, req mcp.Request, tool string, start time.Time, res mcp.Result, callErr error) {
	if d.Pool == nil {
		return
	}
	id, _ := d.identityBearer(ctx, bearerFromRequest(req))
	ok := callErr == nil
	detail := ""
	if callErr != nil {
		detail = callErr.Error()
	} else if ctr, isRes := res.(*mcp.CallToolResult); isRes && ctr != nil && ctr.IsError {
		ok = false
		detail = "tool error"
	}
	// the audit row must never fail the call it audits
	if err := repo.NewHardening(d.Pool).MCPAuditInsert(
		context.WithoutCancel(ctx),
		id.Actor.TenantID, id.Actor.UserID, id.Actor.Name,
		tool, ok, time.Since(start).Milliseconds(), detail,
	); err != nil && d.Logger != nil {
		d.Logger.Warn("mcp audit insert failed", "tool", tool, "err", err)
	}
}
