package mcpsrv

// toolREST is the REST counterpart of every MCP tool: "METHOD /path", with
// the path exactly as registered under /api/v1. This map is the
// machine-checkable statement of the repo's parity rule — anything a user
// can do over REST, an agent can do over MCP against the same service
// method. Two tests guard it:
//
//   - mcpsrv:  every registered tool must have an entry here (new tool with
//     no REST twin fails the suite; so does removing a tool but keeping the
//     entry, via the golden-surface test),
//   - httpapi: every mapped counterpart must exist as a registered route on
//     the live router (drift — a renamed or dropped REST path — fails).
//
// Keep the entries as plain "METHOD /path" strings; tests split on the
// space. Paths are relative to /api/v1; a leading "//" escapes to the host
// root (server_info's /version lives outside the versioned mount).
var toolREST = map[string]string{
	"ai_similar_tickets":           "GET /ai/similar/{ref}",
	"ai_status":                    "GET /ai/status",
	"ai_summarize":                 "GET /ai/summary/{ref}",
	"ai_triage":                    "GET /ai/triage/{ref}",
	"approvals_pending":            "GET /approvals/pending",
	"asset_checkin":                "POST /cmdb/assets/{tag}/checkin",
	"asset_checkout":               "POST /cmdb/assets/{tag}/checkout",
	"asset_custody_list":           "GET /cmdb/assets/{tag}/custody",
	"asset_upsert":                 "PUT /cmdb/assets/{tag}",
	"assets_search":                "GET /cmdb/assets",
	"audit_search":                 "GET /audit",
	"audit_verify":                 "POST /audit/verify",
	"catalog_approve":              "POST /catalog/orders/{ref}/approve",
	"catalog_cancel_order":         "POST /catalog/orders/{ref}/cancel",
	"catalog_list":                 "GET /catalog",
	"catalog_order":                "POST /catalog/orders",
	"catalog_order_get":            "GET /catalog/orders/{ref}",
	"catalog_orders":               "GET /catalog/orders",
	"catalog_reject":               "POST /catalog/orders/{ref}/reject",
	"change_approve":               "POST /changes/{ref}/approve",
	"change_conflicts":             "GET /changes/{ref}/conflicts",
	"change_create":                "POST /changes",
	"change_freeze_delete":         "DELETE /change-freezes/{id}",
	"change_freeze_upsert":         "POST /change-freezes",
	"change_freezes_list":          "GET /change-freezes",
	"change_get":                   "GET /changes/{ref}",
	"change_models_list":           "GET /change-models",
	"change_reject":                "POST /changes/{ref}/reject",
	"change_schedule":              "PATCH /changes/{ref}",
	"change_search":                "GET /changes",
	"change_submit_for_approval":   "POST /changes/{ref}/submit",
	"problem_create":               "POST /problems",
	"problem_search":               "GET /problems",
	"problem_get":                  "GET /problems/{ref}",
	"problem_update":               "PATCH /problems/{ref}",
	"profile_update":               "PATCH /me/profile",
	"problem_transition":           "POST /problems/{ref}/transitions",
	"problem_add_why":              "POST /problems/{ref}/whys",
	"problem_set_fishbone":         "PUT /problems/{ref}/fishbone",
	"problem_link_ticket":          "POST /problems/{ref}/tickets",
	"problem_unlink_ticket":        "DELETE /problems/{ref}/tickets/{ticketRef}",
	"problem_attach_known_error":   "PUT /problems/{ref}/known-error",
	"incident_declare":             "POST /incidents",
	"incident_list":                "GET /incidents",
	"incident_get":                 "GET /incidents/{ref}",
	"incident_post_comm":           "POST /incidents/{ref}/comms",
	"incident_resolve":             "POST /incidents/{ref}/resolve",
	"incident_complete_pir":        "POST /incidents/{ref}/pir",
	"incident_mark_affected":       "POST /incidents/{ref}/affected",
	"service_status_list":          "GET /portal/status",
	"alerts_list":                  "GET /alerts",
	"alert_ingest":                 "POST /alerts/ingest",
	"alert_acknowledge":            "POST /alerts/{id}/acknowledge",
	"change_transition":            "POST /changes/{ref}/transition",
	"ci_create_or_update":          "POST /cmdb/cis",
	"ci_get":                       "GET /cmdb/cis/{ref}",
	"ci_impact_analysis":           "GET /cmdb/impact/{ref}",
	"ci_merge":                     "POST /cmdb/cis/{ref}/merge",
	"ci_relationships_add":         "POST /cmdb/relationships",
	"cmdb_search":                  "GET /cmdb/cis",
	"cmdb_type_upsert":             "PUT /cmdb/types/{name}",
	"cmdb_types_list":              "GET /cmdb/types",
	"contract_upsert":              "PUT /cmdb/contracts/{number}",
	"contracts_list":               "GET /cmdb/contracts",
	"discovery_submit":             "POST /discovery/inventory",
	"email_ingestions":             "GET /email/ingestions",
	"groups_list":                  "GET /groups",
	"kb_get":                       "GET /kb/articles/{ref}",
	"kb_publish":                   "POST /kb/articles/{ref}/transition",
	"kb_search":                    "GET /kb/articles",
	"kb_space":                     "PUT /kb/spaces/{name}",
	"kb_suggest":                   "GET /kb/suggest",
	"kb_upsert":                    "POST /kb/articles",
	"license_upsert":               "PUT /cmdb/licenses/{name}",
	"licenses_list":                "GET /cmdb/licenses",
	"notification_preferences_get": "GET /notifications/prefs",
	"notification_preferences_set": "PUT /notifications/prefs",
	"notifications_list":           "GET /notifications",
	"notifications_mark_read":      "POST /notifications/read-all",
	"features_list":                "GET /features",
	"features_set":                 "PUT /features/{key}",
	"onboarding_status":            "GET /onboarding/status",
	"password_change":              "POST /me/password",
	"permissions_check":            "GET /auth/permissions",
	"queue_my_inbox":               "GET /tickets/queue",
	"queues_list":                  "GET /queues",
	"reports_summary":              "GET /reports/summary",
	"oncall_now":                   "GET /oncall/now",
	"oncall_shift_create":          "POST /oncall/shifts",
	"oncall_shift_delete":          "DELETE /oncall/shifts/{id}",
	"oncall_rota_expand":           "POST /oncall/expand",
	"reports_scorecards":           "GET /reports/scorecards",
	"routing_rules_delete":         "DELETE /routing-rules/{id}",
	"routing_rules_list":           "GET /routing-rules",
	"routing_rules_upsert":         "POST /routing-rules",
	"routing_simulate":             "POST /routing/simulate",
	"ticket_explain":               "GET /tickets/{id}/explain",
	"automations_list":             "GET /automations",
	"automation_upsert":            "POST /automations",
	"automation_delete":            "DELETE /automations/{id}",
	"saved_view_delete":            "DELETE /saved-views/{id}",
	"saved_view_save":              "POST /saved-views",
	"saved_views_list":             "GET /saved-views",
	"server_info":                  "GET //version",
	"service_map":                  "GET /cmdb/graph",
	"sla_calendars_list":           "GET /sla/calendars",
	"sla_calendar_upsert":          "PUT /sla/calendars/{name}",
	"sla_calendar_delete":          "DELETE /sla/calendars/{id}",
	"sla_policies_delete":          "DELETE /sla/policies/{id}",
	"sla_policies_list":            "GET /sla/policies",
	"sla_policies_upsert":          "PUT /sla/policies/{name}",
	"sla_report":                   "GET /sla/report",
	"sla_status":                   "GET /sla/timers",
	"tenant_export":                "GET /export/tenant",
	"ticket_bulk_update":           "POST /tickets/bulk",
	"ticket_comment_add":           "POST /tickets/{id}/comments",
	"ticket_create":                "POST /tickets",
	"ticket_get":                   "GET /tickets/{id}",
	"ticket_merge":                 "POST /tickets/{id}/merge",
	"macros_list":                  "GET /macros",
	"macro_upsert":                 "POST /macros",
	"macro_delete":                 "DELETE /macros/{id}",
	"ticket_apply_macro":           "POST /tickets/{id}/macro",
	"ticket_checklist_list":        "GET /tickets/{id}/checklist",
	"ticket_checklist_upsert":      "POST /tickets/{id}/checklist",
	"ticket_checklist_toggle":      "PATCH /tickets/{id}/checklist/{item}",
	"ticket_time_log":              "POST /tickets/{id}/time",
	"ticket_time_list":             "GET /tickets/{id}/time",
	"presence_heartbeat":           "POST /tickets/{id}/presence",
	"ticket_rate":                  "POST /tickets/{id}/rating",
	"ticket_schema":                "GET /ticket-schema",
	"ticket_transition":            "POST /tickets/{id}/transition",
	"ticket_withdraw":              "POST /tickets/{id}/withdraw",
	"ticket_update":                "PATCH /tickets/{id}",
	"tickets_import":               "POST /imports/tickets",
	"tickets_my_queue":             "GET /tickets/queue",
	"tickets_search":               "GET /tickets",
	"users_import":                 "POST /imports/users",
	"whoami":                       "GET /whoami",
	"workflow_status_add":          "POST /ticket-workflow/statuses",
	"workflow_status_delete":       "DELETE /ticket-workflow/statuses/{key}",
	"workflow_field_add":           "POST /ticket-workflow/fields",
	"workflow_field_delete":        "DELETE /ticket-workflow/fields/{type}/{key}",
	"workflow_transition_add":      "POST /ticket-workflow/transitions",
	"workflow_transition_delete":   "DELETE /ticket-workflow/transitions/{type}/{from}/{to}",
}

// RESTCounterpart returns the tool's documented REST operation, if any.
func RESTCounterpart(tool string) (method, path string, ok bool) {
	m, ok := toolREST[tool]
	if !ok {
		return "", "", false
	}
	for i := 0; i < len(m); i++ {
		if m[i] == ' ' {
			return m[:i], m[i+1:], true
		}
	}
	return "", "", false
}

// ToolRESTMap exposes the parity table for cross-package tests.
func ToolRESTMap() map[string]string {
	out := make(map[string]string, len(toolREST))
	for k, v := range toolREST {
		out[k] = v
	}
	return out
}
