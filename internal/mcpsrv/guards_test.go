package mcpsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Day-9 MCP hardening acceptance:
//  1. tools/list mirrors the caller's grants (hidden tools = honest surface)
//  2. every tools/call lands an audit row with the ok flag
//  3. an admin token can exercise EVERY registered tool (schema drift + parity)
//  4. a requester token is cleanly refused on the staff surface
//
// Together these are the promise of the guard middleware: the tool surface an
// agent sees is the tool surface its token can actually use, and nothing an
// agent does goes unlogged.

// listTools returns the visible tool names for one identity's session.
func listTools(env *mcpEnv) map[string]bool {
	res, err := env.session.ListTools(context.Background(), nil)
	if err != nil {
		env.t.Fatal(err)
	}
	names := make(map[string]bool, len(res.Tools))
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	return names
}

func TestToolsListMirrorsGrants(t *testing.T) {
	f := newMCPFixture(t)
	admin := toolSetOf(t, f, "admin")
	agent := toolSetOf(t, f, "agent")
	requester := toolSetOf(t, f, "requester")
	scoped := toolSetOf(t, f, "scoped")

	mustHave := func(set map[string]bool, want ...string) {
		t.Helper()
		for _, w := range want {
			if !set[w] {
				t.Errorf("tool %s should be visible", w)
			}
		}
	}
	mustNot := func(set map[string]bool, no ...string) {
		t.Helper()
		for _, n := range no {
			if set[n] {
				t.Errorf("tool %s should be hidden for this grant", n)
			}
		}
	}

	// Meta and personal-scope tools never need a domain permission: even the
	// narrowest token must see them.
	for name, set := range map[string]map[string]bool{"agent": agent, "requester": requester, "scoped": scoped} {
		_ = name
		mustHave(set, "server_info", "whoami", "permissions_check", "ai_status", "notifications_list")
	}
	if len(admin) < 60 {
		t.Fatalf("admin should see the full surface, got %d tools", len(admin))
	}

	// admin sees everything every other role sees.
	for _, set := range []map[string]bool{agent, requester, scoped} {
		for name := range set {
			if !admin[name] {
				t.Errorf("tool %s visible to a lesser role but not admin", name)
			}
		}
	}

	// agent: does support work, cannot configure it.
	mustHave(agent, "ticket_transition", "change_approve", "kb_upsert", "kb_publish", "sla_status", "queue_my_inbox", "oncall_now")
	mustNot(agent, "sla_policies_upsert", "routing_rules_upsert", "sla_calendar_upsert",
		"oncall_shift_create")

	// requester: self-service only.
	mustHave(requester, "ticket_create", "catalog_list", "catalog_order", "kb_search")
	mustNot(requester, "kb_upsert", "kb_publish", "cmdb_search", "change_search", "sla_status",
		"routing_rules_upsert", "discovery_submit", "problem_create", "problem_get",
		"incident_declare", "incident_list")

	// scoped agent token (tickets:read only): read path yes, everything else no.
	mustHave(scoped, "tickets_search", "ticket_get", "tickets_my_queue", "ai_triage", "ticket_rate")
	mustNot(scoped, "ticket_create", "ticket_transition", "change_get", "kb_search",
		"catalog_list", "cmdb_search", "sla_status", "routing_rules_list", "queue_my_inbox",
		"reports_summary", "reports_scorecards", "problem_search", "incident_get", "oncall_now")
}

func toolSetOf(t *testing.T, f *mcpFixture, who string) map[string]bool {
	t.Helper()
	return listTools(f.session(t, who))
}

func TestMCPAuditRows(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")
	requester := f.session(t, "requester")

	admin.callTool("server_info", map[string]any{}, &struct {
		Name string `json:"name"`
	}{})
	requester.callToolError("ticket_transition", map[string]any{"id": "INC-9999", "to": "in_progress"})

	ctx := context.Background()
	var okCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM mcp_tool_calls WHERE tenant_id = $1 AND tool = 'server_info' AND ok`,
		f.tenantID).Scan(&okCount); err != nil {
		t.Fatal(err)
	}
	if okCount == 0 {
		t.Error("successful server_info call was not audited")
	}
	var denyCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM mcp_tool_calls WHERE tenant_id = $1 AND tool = 'ticket_transition' AND NOT ok`,
		f.tenantID).Scan(&denyCount); err != nil {
		t.Fatal(err)
	}
	if denyCount == 0 {
		t.Error("refused ticket_transition call was not audited as a failure")
	}
	// actor attribution survived the middleware
	var actor string
	if err := f.pool.QueryRow(ctx,
		`SELECT actor_name FROM mcp_tool_calls WHERE tenant_id = $1 AND tool = 'server_info' AND ok
		 ORDER BY created_at DESC LIMIT 1`, f.tenantID).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if actor != "admin" {
		t.Errorf("audit actor = %q, want admin", actor)
	}
}

// TestMCPAdminExercisesEveryTool is the headline acceptance test: one seeded
// world, then every registered tool called in dependency order with valid
// arguments as admin. A transport error or a permission denial on ANY tool
// fails the run; the only tolerated non-successes are state preconditions
// listed below (nothing here can un-decide an approval it just auto-skipped).
func TestMCPAdminExercisesEveryTool(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")

	// ---------- seed: entities the argument table points at ----------
	var tk, tkDup ticketSummaryOut
	admin.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "matrix ticket", "description": "cannot login to mail",
	}, &tk)
	if tk.ID == "" || tk.Number == "" {
		t.Fatalf("ticket seed missing id/number: %+v", tk)
	}
	admin.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "matrix duplicate ticket", "description": "duplicate login issue",
	}, &tkDup)
	var seededChecklist struct {
		ID string `json:"id"`
	}
	admin.callTool("ticket_checklist_upsert", map[string]any{
		"ticket_id": tk.Number, "title": "verify network connectivity", "required": true,
	}, &seededChecklist)
	admin.callTool("cmdb_type_upsert", map[string]any{"name": "mcp-server", "class": "hardware"}, &ciIDOut{})
	var ciA, ciB ciIDOut
	admin.callTool("ci_create_or_update", map[string]any{"name": "mcp-host-a", "type": "mcp-server"}, &ciA)
	admin.callTool("ci_create_or_update", map[string]any{"name": "mcp-host-b", "type": "mcp-server"}, &ciB)
	var chg changeView
	admin.callTool("change_create", map[string]any{
		"short_description":   "matrix change",
		"implementation_plan": "do the thing",
		"backout_plan":        "undo the thing",
	}, &chg)
	admin.callTool("kb_space", map[string]any{"name": "mcp-space"}, &struct{}{})
	var art kbArticleOut
	admin.callTool("kb_upsert", map[string]any{
		"space": "mcp-space", "title": "mcp article", "body": "reboot it",
	}, &art)
	// Problem records + a declared major incident, created through the same
	// MCP surface so the matrix below has real refs to exercise. The problem
	// is walked to 'fix' here so the matrix gets exactly one clean step per
	// tool (the coverage gate demands a 1:1 mapping).
	var prob struct {
		Number string `json:"number"`
	}
	admin.callTool("problem_create", map[string]any{
		"title": "matrix problem", "severity": "high", "cause": "capacitor drift",
		"tickets": []string{tk.Number},
	}, &prob)
	for _, to := range []string{"assess", "investigate", "fix"} {
		admin.callTool("problem_transition", map[string]any{"ref": prob.Number, "to": to}, &struct{}{})
	}
	var rule ruleOut
	admin.callTool("routing_rules_upsert", map[string]any{
		"name": "matrix rule", "actions": map[string]any{"priority": "high"},
	}, &rule)
	var pol policyIDOut
	admin.callTool("sla_policies_upsert", map[string]any{
		"name": "matrix sla", "first_response_minutes": 60,
	}, &pol)
	// Calendar the delete step consumes at the end of the matrix; the upsert
	// step maintains its sibling instead, keeping every entry single-shot.
	var cal struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	admin.callTool("sla_calendar_upsert", map[string]any{
		"name": "matrix sla cal", "timezone": "UTC",
		"hours":      map[string]any{"mon": []map[string]string{{"start": "08:00", "end": "17:00"}}},
		"exceptions": []map[string]any{{"day": "2026-12-25", "name": "Christmas", "kind": "off"}},
	}, &cal)

	// Catalog authoring is REST-only (a human curates the storefront), so seed
	// through the service with an admin grant context.
	adminActor := mcpActor(f.adminID, f.tenantID, tenant.RoleAdmin)
	actx := authz.WithGrant(tenant.WithActor(context.Background(), adminActor), authz.GrantFor(adminActor, nil))
	// On-call stage: a group (created through the service — group authoring is
	// REST/admin surface) and a warm shift the delete step later removes.
	if _, err := routing.New(f.cfg, f.pool, testLogger()).UpsertGroup(actx, "matrix rota", routing.GroupInput{}); err != nil {
		t.Fatal(err)
	}
	var warmShift struct {
		ID string `json:"id"`
	}
	warmFrom := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	warmTo := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	admin.callTool("oncall_shift_create", map[string]any{
		"group": "matrix rota", "user": f.adminID,
		"starts_at": warmFrom, "ends_at": warmTo, "kind": "override", "note": "warm-up",
	}, &warmShift)
	ticketSvc := tickets.New(f.cfg, f.pool, testLogger())
	catSvc := catalog.New(f.cfg, f.pool, testLogger(), ticketSvc, change.New(f.cfg, f.pool, testLogger()))
	if _, err := catSvc.UpsertCategory(actx, "mcp cat", "", "", 10); err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	if _, err := catSvc.UpsertItem(actx, "mcp-widget", catalog.ItemInput{Category: "mcp cat", ApprovalReq: &no}); err != nil {
		t.Fatal(err)
	}
	if _, err := catSvc.UpsertItem(actx, "mcp-secure", catalog.ItemInput{Category: "mcp cat", ApprovalReq: &yes}); err != nil {
		t.Fatal(err)
	}
	orderSecure := func() string {
		o, err := catSvc.Order(actx, catalog.OrderInput{
			Reason: "matrix", Items: []catalog.OrderLine{{Item: "mcp-secure", Quantity: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return o.Number
	}
	ordCancels, ordDecides := orderSecure(), orderSecure()

	// ---------- the matrix ----------
	schedStart := time.Now().UTC().Add(24 * time.Hour)
	sched := schedStart.Format(time.RFC3339)
	schedEnd := schedStart.Add(time.Hour).Format(time.RFC3339)
	type step struct {
		tool string
		args map[string]any
	}
	matrix := []step{
		{"server_info", map[string]any{}},
		{"whoami", map[string]any{}},
		{"permissions_check", map[string]any{"permission": "tickets:read"}},
		{"ticket_schema", map[string]any{}},
		{"tickets_search", map[string]any{"q": "matrix"}},
		{"tickets_my_queue", map[string]any{}},
		{"ticket_get", map[string]any{"id": tk.Number}},
		{"ticket_update", map[string]any{"id": tk.Number, "title": "matrix ticket v2"}},
		{"ticket_comment_add", map[string]any{"id": tk.Number, "body": "matrix note"}},
		{"ticket_transition", map[string]any{"id": tk.Number, "to": "in_progress"}},
		{"ticket_withdraw", map[string]any{"id": tk.Number, "comment": "matrix probe"}},
		{"ticket_merge", map[string]any{"id": tkDup.Number, "into": tk.Number, "reason": "duplicate"}},
		{"macro_upsert", map[string]any{"name": "matrix-greeting", "body_template": "Hi {{requester.name}}, reviewing {{ticket.number}}."}},
		{"macros_list", map[string]any{}},
		{"ticket_apply_macro", map[string]any{"id": tk.Number, "macro": "matrix-greeting", "dry_run": true}},
		{"macro_delete", map[string]any{"id": "matrix-greeting"}},
		{"ticket_checklist_upsert", map[string]any{"ticket_id": tk.Number, "title": "check logs", "required": false}},
		{"ticket_checklist_list", map[string]any{"id": tk.Number}},
		{"ticket_checklist_toggle", map[string]any{"ticket_id": tk.Number, "item_id": seededChecklist.ID, "done": true}},
		{"ticket_time_log", map[string]any{"ticket_id": tk.Number, "minutes": 15, "billable": true, "note": "triaged incident"}},
		{"ticket_time_list", map[string]any{"id": tk.Number}},
		{"presence_heartbeat", map[string]any{"id": tk.Number, "state": "viewing"}},
		{"ticket_bulk_update", map[string]any{"ids": []string{tk.ID}, "priority": "high"}},
		{"ticket_rate", map[string]any{"ticket": tk.Number, "score": 5, "comment": "matrix"}},
		{"reports_summary", map[string]any{"days": 7}},
		{"reports_scorecards", map[string]any{"days": 30}},
		{"email_ingestions", map[string]any{"limit": 5}},
		{"users_import", map[string]any{"csv": "email,role\nmatrix-import@example.test,agent\n", "dry_run": true}},
		{"tickets_import", map[string]any{"csv": "title,priority\nmatrix import row,low\n", "dry_run": true}},
		{"tenant_export", map[string]any{}},
		{"onboarding_status", map[string]any{}},
		{"features_list", map[string]any{}},
		{"features_set", map[string]any{"key": "ai_suggestions", "enabled": true, "note": "matrix"}},
		{"audit_search", map[string]any{"limit": 5}},
		{"audit_verify", map[string]any{}},
		{"ticket_create", map[string]any{"type": "incident", "title": "matrix ticket 2"}},
		{"groups_list", map[string]any{}},
		{"queues_list", map[string]any{}},
		{"queue_my_inbox", map[string]any{}},
		{"routing_rules_list", map[string]any{}},
		{"routing_rules_upsert", map[string]any{"name": "matrix rule 2", "actions": map[string]any{"priority": "medium"}}},
		{"routing_rules_delete", map[string]any{"id": rule.Rule.ID}},
		{"routing_simulate", map[string]any{"type": "incident", "title": "matrix sim"}},
		{"ticket_explain", map[string]any{"ticket": tk.Number}},
		{"automation_upsert", map[string]any{"name": "matrix auto 1", "trigger": "ticket_updated", "actions": map[string]any{"priority": "high"}}},
		{"automations_list", map[string]any{}},
		{"automation_delete", map[string]any{"id": "matrix auto 1"}},
		{"notifications_list", map[string]any{}},
		{"notifications_mark_read", map[string]any{}},
		{"notification_preferences_get", map[string]any{}},
		{"notification_preferences_set", map[string]any{"digest": "daily"}},
		{"sla_status", map[string]any{"ticket": tk.Number}},
		{"sla_policies_list", map[string]any{}},
		{"sla_calendars_list", map[string]any{}},
		{"sla_report", map[string]any{}},
		{"sla_policies_upsert", map[string]any{"name": "matrix sla 2", "first_response_minutes": 120}},
		{"sla_policies_delete", map[string]any{"id": pol.ID, "confirm": true}},
		{"sla_calendar_upsert", map[string]any{"name": "matrix sla cal 2",
			"hours": map[string]any{"tue": []map[string]string{{"start": "09:00", "end": "12:00"}}}}},
		{"sla_calendar_delete", map[string]any{"id": cal.ID, "confirm": true}},
		{"oncall_now", map[string]any{}},
		{"oncall_shift_create", map[string]any{"group": "matrix rota", "user": f.adminID,
			"starts_at": time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
			"ends_at":   time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)}},
		{"oncall_shift_delete", map[string]any{"id": warmShift.ID, "confirm": true}},
		{"oncall_rota_expand", map[string]any{"group": "matrix rota", "weekday": "mon",
			"start": "09:00", "hours": 24, "weeks": 2, "users": []string{f.adminID}}},
		{"cmdb_types_list", map[string]any{}},
		{"cmdb_type_upsert", map[string]any{"name": "matrix-type", "class": "cloud"}},
		{"cmdb_search", map[string]any{"q": "mcp-host"}},
		{"ci_get", map[string]any{"ref": ciA.ID}},
		{"ci_create_or_update", map[string]any{"name": "mcp-host-c", "type": "mcp-server"}},
		{"ci_relationships_add", map[string]any{"source": ciB.ID, "target": ciA.ID, "relation": "depends_on"}},
		{"ci_impact_analysis", map[string]any{"ci": ciA.ID}},
		{"service_map", map[string]any{}},
		{"assets_search", map[string]any{}},
		{"asset_upsert", map[string]any{"asset_tag": "AST-MCP-1", "name": "MCP Laptop"}},
		{"asset_checkout", map[string]any{"asset_tag": "AST-MCP-1", "user": f.adminID, "condition": "new"}},
		{"asset_custody_list", map[string]any{"asset_tag": "AST-MCP-1"}},
		{"asset_checkin", map[string]any{"asset_tag": "AST-MCP-1", "status": "procured", "condition": "good"}},
		{"contracts_list", map[string]any{}},
		{"contract_upsert", map[string]any{"number": "CT-MCP-1", "title": "MCP Support"}},
		{"licenses_list", map[string]any{}},
		{"license_upsert", map[string]any{"name": "MCP License", "seats": 10}},
		{"discovery_submit", map[string]any{"items": []map[string]any{
			{"sys_id": "mcp-disc-1", "name": "mcp-disc-host", "type": "mcp-server"},
		}}},
		{"ci_merge", map[string]any{"from": "mcp-disc-host", "into": ciA.ID}},
		{"change_search", map[string]any{}},
		{"change_get", map[string]any{"ref": chg.Number}},
		{"change_models_list", map[string]any{}},
		{"approvals_pending", map[string]any{}},
		{"change_freeze_upsert", map[string]any{
			"name": "MCP Freeze", "reason": "Holiday freeze",
			"starts_at":   time.Now().UTC().Add(240 * time.Hour).Format(time.RFC3339),
			"ends_at":     time.Now().UTC().Add(264 * time.Hour).Format(time.RFC3339),
			"enforcement": "warn",
		}},
		{"change_freezes_list", map[string]any{}},
		{"change_freeze_delete", map[string]any{"id": "MCP Freeze"}},
		{"change_transition", map[string]any{"change": chg.Number, "to": "assess"}},
		{"change_schedule", map[string]any{
			"change": chg.Number, "scheduled_start": sched, "scheduled_end": schedEnd,
		}},
		{"change_conflicts", map[string]any{"change": chg.Number}},
		{"change_submit_for_approval", map[string]any{"change": chg.Number}},
		{"change_approve", map[string]any{"change": chg.Number, "comment": "matrix"}},
		{"change_reject", map[string]any{"change": chg.Number, "comment": "matrix"}},
		{"change_create", map[string]any{"short_description": "matrix change 2"}},
		{"catalog_list", map[string]any{}},
		{"catalog_order", map[string]any{"reason": "matrix", "items": []map[string]any{{"item": "mcp-widget"}}}},
		{"catalog_order_get", map[string]any{"order": ordCancels}},
		{"catalog_orders", map[string]any{}},
		{"catalog_cancel_order", map[string]any{"order": ordCancels}},
		{"catalog_approve", map[string]any{"order": ordDecides}},
		{"catalog_reject", map[string]any{"order": ordDecides, "comment": "matrix"}},
		{"kb_search", map[string]any{"q": "mcp"}},
		{"kb_get", map[string]any{"article": art.Article.Number}},
		{"kb_suggest", map[string]any{"text": "mcp article"}},
		{"kb_upsert", map[string]any{"space": "mcp-space", "title": "mcp article 2", "body": "still reboot"}},
		{"kb_publish", map[string]any{"article": art.Article.Number, "to": "in_review"}},
		{"kb_space", map[string]any{"name": "matrix-space-2"}},
		{"ai_status", map[string]any{}},
		{"ai_triage", map[string]any{"ticket": tk.Number}},
		{"ai_similar_tickets", map[string]any{"ticket": tk.Number}},
		{"ai_summarize", map[string]any{"ticket": tk.Number}},
		{"problem_update", map[string]any{"ref": prob.Number, "detection_method": "monitoring"}},
		{"problem_add_why", map[string]any{"ref": prob.Number, "question": "why?", "answer": "drift"}},
		{"problem_set_fishbone", map[string]any{"ref": prob.Number,
			"categories": map[string][]string{"hardware": {"capacitor"}}}},
		{"problem_link_ticket", map[string]any{"ref": prob.Number, "ticket": tk.Number}},
		{"problem_unlink_ticket", map[string]any{"ref": prob.Number, "ticket": tk.Number}},
		{"problem_create", map[string]any{"title": "matrix problem 2"}},
		{"problem_attach_known_error", map[string]any{"ref": prob.Number, "article": art.Article.Number}},
		{"problem_transition", map[string]any{"ref": prob.Number, "to": "known_error"}},
		{"problem_get", map[string]any{"ref": prob.Number}},
		{"problem_search", map[string]any{"q": "matrix"}},
		{"incident_declare", map[string]any{"ticket": tk.Number, "severity": "critical",
			"impact_statement": "matrix impact"}},
		{"incident_mark_affected", map[string]any{"ref": tk.Number}},
		{"service_status_list", map[string]any{}},
		{"alert_ingest", map[string]any{"fingerprint": "mcp-fp-1", "title": "CPU High", "severity": "high", "status": "firing"}},
		{"alerts_list", map[string]any{}},
		{"alert_acknowledge", map[string]any{"id": "mcp-fp-1"}},
		{"incident_post_comm", map[string]any{"ref": tk.Number, "body": "matrix update"}},
		{"incident_resolve", map[string]any{"ref": tk.Number}},
		{"incident_complete_pir", map[string]any{"ref": tk.Number, "notes": "matrix PIR"}},
		{"incident_get", map[string]any{"ref": tk.Number}},
		{"incident_list", map[string]any{}},
		{"profile_update", map[string]any{"display_name": "Matrix Admin"}},
		{"password_change", map[string]any{"current_password": "not-the-hash", "new_password": "matrix-pass-1"}},
		{"workflow_status_add", map[string]any{"type": "incident", "name": "matrix_hold", "category": "pending"}},
		{"workflow_field_add", map[string]any{"type": "incident", "key": "matrix_note", "label": "Matrix note"}},
		{"workflow_transition_add", map[string]any{"type": "incident", "from": "new", "to": "matrix_hold"}},
		{"saved_view_save", map[string]any{"name": "Matrix queue", "query_params": map[string]any{"status": "new"}}},
		{"saved_views_list", map[string]any{}},
		{"saved_view_delete", map[string]any{"id": "Matrix queue", "confirm": true}},
		{"workflow_transition_delete", map[string]any{
			"type": "incident", "from": "new", "to": "matrix_hold", "confirm": true,
		}},
		{"workflow_field_delete", map[string]any{"type": "incident", "key": "matrix_note", "confirm": true}},
		{"workflow_status_delete", map[string]any{"key": "matrix_hold", "confirm": true}},
	}

	// State tolerances: calls that cannot both make sense in sequence and
	// succeed (submit auto-approves when admin is sole candidate; there is no
	// manager user in this tenant, so admin is not a catalog candidate).
	tolerated := map[string]string{ // #nosec G101 -- describes why password_change is expected to fail
		"change_approve":  "the active step is agent peer review; admin is not its candidate",
		"change_reject":   "same peer-review step owns the veto",
		"catalog_approve": "no manager-role candidate in tenant",
		"catalog_reject":  "no manager-role candidate in tenant",
		"ticket_withdraw": "the matrix ticket is not awaiting approval — the state gate must deny",
		"password_change": "fixture users store a non-verifying hash, so the current password never matches",
	}

	// Coverage gate: the matrix must hit exactly the registered surface.
	seen := listTools(admin)
	if len(seen) != len(matrix) {
		t.Errorf("matrix has %d entries but tools/list reports %d", len(matrix), len(seen))
	}
	for _, s := range matrix {
		if !seen[s.tool] {
			t.Errorf("matrix calls %s which is not registered", s.tool)
		}
		delete(seen, s.tool)
	}
	for missing := range seen {
		t.Errorf("tool %s is registered but never exercised", missing)
	}

	for _, s := range matrix {
		res, err := admin.session.CallTool(context.Background(),
			&mcp.CallToolParams{Name: s.tool, Arguments: s.args})
		if err != nil {
			t.Errorf("%s: transport error: %v", s.tool, err)
			continue
		}
		text := toolText(res)
		if strings.Contains(text, "permission denied") {
			t.Errorf("%s: permission denied despite admin grant: %s", s.tool, text)
			continue
		}
		if res.IsError {
			if why, ok := tolerated[s.tool]; ok {
				t.Logf("tolerated %s: %s (%s)", s.tool, text, why)
			} else {
				t.Errorf("%s failed: %s", s.tool, text)
			}
		}
	}
}

// TestMCPRequesterDenials proves the same tools that just carried admin
// cleanly refuse a requester with a permission error — through MCP, not by
// accident of validation order.
func TestMCPRequesterDenials(t *testing.T) {
	f := newMCPFixture(t)
	req := f.session(t, "requester")

	// A requester touching someone else's ticket gets "not found" (own-only
	// visibility, the stricter answer). On a ticket the requester owns, the
	// lookup passes and the missing tickets:transition permission surfaces.
	var own ticketSummaryOut
	req.callTool("ticket_create", map[string]any{"type": "incident", "title": "mine"}, &own)
	if text := req.callToolError("ticket_transition",
		map[string]any{"id": own.Number, "to": "in_progress"}); !strings.Contains(text, "permission denied") {
		t.Errorf("own-ticket transition refused with %q, want permission denied", text)
	}

	denials := []struct {
		tool string
		args map[string]any
	}{
		{"routing_rules_upsert", map[string]any{"name": "x", "actions": map[string]any{"priority": "high"}}},
		{"routing_rules_delete", map[string]any{"id": "00000000-0000-0000-0000-000000000000"}},
		{"sla_policies_upsert", map[string]any{"name": "x"}},
		{"oncall_now", map[string]any{}},
		{"oncall_shift_create", map[string]any{"group": "x", "user": "x",
			"starts_at": "2026-11-01T08:00:00Z", "ends_at": "2026-11-02T08:00:00Z"}},
		{"sla_policies_delete", map[string]any{"id": "00000000-0000-0000-0000-000000000000", "confirm": true}},
		{"sla_status", map[string]any{"ticket": "INC-9999"}},
		{"cmdb_type_upsert", map[string]any{"name": "x", "class": "hardware"}},
		{"cmdb_search", map[string]any{}},
		{"ci_create_or_update", map[string]any{"name": "x"}},
		{"ci_relationships_add", map[string]any{"source": "x", "target": "y", "relation": "depends_on"}},
		{"discovery_submit", map[string]any{"items": []map[string]any{{"sys_id": "d", "name": "d"}}}},
		{"kb_upsert", map[string]any{"space": "any", "title": "x"}},
		{"kb_publish", map[string]any{"article": "KB-9999", "to": "in_review"}},
		{"change_create", map[string]any{"short_description": "x"}},
		{"change_search", map[string]any{}},
		{"change_submit_for_approval", map[string]any{"change": "CHG-9999"}},
	}
	for _, d := range denials {
		text := req.callToolError(d.tool, d.args)
		if !strings.Contains(text, "permission denied") {
			t.Errorf("%s refused with %q, want permission denied", d.tool, text)
		}
	}

	// change_approve gates on candidacy after the read; a requester without
	// change:read sees the change as invisible — refused, just quieter.
	if text := req.callToolError("change_approve",
		map[string]any{"change": "CHG-9999"}); !strings.Contains(text, "not found") &&
		!strings.Contains(text, "permission denied") {
		t.Errorf("change_approve refused with %q, want not found or permission denied", text)
	}
}

func TestMCPResourcesAndPrompts(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")
	requester := f.session(t, "requester")
	ctx := context.Background()

	var tk ticketSummaryOut
	admin.callTool("ticket_create", map[string]any{"type": "incident", "title": "resource probe"}, &tk)
	admin.callTool("cmdb_type_upsert", map[string]any{"name": "probe-type", "class": "hardware"}, &ciIDOut{})
	admin.callTool("ci_create_or_update", map[string]any{"name": "probe-ci", "type": "probe-type"}, &ciIDOut{})

	res, err := admin.session.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range res.Resources {
		got[r.URI] = true
	}
	for _, want := range []string{"qt://queues", "qt://schema/tickets"} {
		if !got[want] {
			t.Errorf("resource %s not listed", want)
		}
	}

	read := func(uri string) string {
		out, err := admin.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("read %s: %v", uri, err)
		}
		if len(out.Contents) == 0 || out.Contents[0].Text == "" {
			t.Fatalf("read %s returned no text", uri)
		}
		return out.Contents[0].Text
	}
	if !strings.Contains(read("qt://tickets/"+tk.Number), tk.Number) {
		t.Error("ticket resource does not contain the ticket")
	}
	if !strings.Contains(read("qt://cmdb/ci/probe-ci"), "probe-ci") {
		t.Error("ci resource does not contain the CI")
	}

	// Prompts: discover + render with a live ticket embedded.
	pres, err := admin.session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range pres.Prompts {
		names[p.Name] = true
	}
	for _, want := range []string{"triage_checklist", "post_incident_review", "change_review"} {
		if !names[want] {
			t.Errorf("prompt %s not offered", want)
		}
	}
	got2, err := admin.session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name: "triage_checklist", Arguments: map[string]string{"ticket": tk.Number},
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range got2.Messages {
		if tc, ok := m.Content.(*mcp.TextContent); ok && strings.Contains(tc.Text, tk.Number) {
			found = true
		}
	}
	if !found {
		t.Error("triage_checklist did not embed the ticket briefing")
	}

	// A requester reading a staff resource gets a refusal, not the data.
	if _, err := requester.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "qt://queues"}); err == nil {
		t.Error("requester read qt://queues but should have been refused")
	}
}
