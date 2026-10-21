package mcpsrv

import (
	"strings"
	"testing"
)

// SLA parity: whatever an agent can see or change about SLAs over MCP, the same
// token could do over REST — no wider, no narrower.

func TestMCPSLAPolicyLifecycle(t *testing.T) {
	e := newMCPEnv(t, "admin")

	// a policy with no target is a typo, and the agent gets told so
	if text := e.callToolError("sla_policies_upsert", map[string]any{"name": "useless"}); !strings.Contains(text, "target") {
		t.Fatalf("missing-target error should say so: %s", text)
	}

	e.callTool("sla_policies_upsert", map[string]any{
		"name":                   "crit-24x7",
		"sort":                   10,
		"conditions":             []map[string]any{{"field": "priority", "op": "eq", "value": "critical"}},
		"first_response_minutes": 30,
		"resolution_minutes":     240,
		"warn_percent":           50,
	}, &policyIDOut{})

	var list policiesOut
	e.callTool("sla_policies_list", map[string]any{}, &list)
	if len(list.Policies) != 1 || list.Policies[0].Name != "crit-24x7" {
		t.Fatalf("list: %+v", list.Policies)
	}
	if list.Policies[0].FirstResponseMins == nil || *list.Policies[0].FirstResponseMins != 30 {
		t.Fatalf("targets lost: %+v", list.Policies[0])
	}
	conds, ok := list.Policies[0].Conditions.([]any)
	if !ok || len(conds) != 1 {
		t.Fatalf("conditions must decode as a list, got %#v", list.Policies[0].Conditions)
	}

	var cal calendarsOut
	e.callTool("sla_calendars_list", map[string]any{}, &cal)
	if len(cal.Calendars) != 0 {
		t.Fatalf("fresh tenant has no calendars: %+v", cal.Calendars)
	}

	// delete requires the confirm handshake, then really goes
	e.callToolError("sla_policies_delete", map[string]any{"id": list.Policies[0].ID})
	e.callTool("sla_policies_delete", map[string]any{"id": list.Policies[0].ID, "confirm": true}, &okOut{})
	var after policiesOut
	e.callTool("sla_policies_list", map[string]any{}, &after)
	if len(after.Policies) != 0 {
		t.Fatalf("policy survived: %+v", after.Policies)
	}
}

func TestMCPSLAStatusThroughTicket(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")

	admin.callTool("sla_policies_upsert", map[string]any{
		"name":                   "all-incident",
		"conditions":             []map[string]any{{"field": "type", "op": "eq", "value": "incident"}},
		"first_response_minutes": 60,
	}, &policyIDOut{})

	var created ticketSummaryOut
	admin.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "Mail gateway down", "priority": "critical",
		"requester_id": f.requesterID,
	}, &created)

	var status slaStatusOut
	admin.callTool("sla_status", map[string]any{"ticket": created.Number}, &status)
	if len(status.Timers) != 1 || status.Timers[0].Kind != "first_response" {
		t.Fatalf("status: %+v", status.Timers)
	}
	if status.Timers[0].State != "running" || status.Timers[0].RemainingMin < 55 {
		t.Fatalf("fresh timer should be running with ~60min left: %+v", status.Timers[0])
	}

	// an agent reads; the requester cannot see SLA machinery at all
	agent := f.session(t, "agent")
	var agentStatus slaStatusOut
	agent.callTool("sla_status", map[string]any{"ticket": created.Number}, &agentStatus)
	if len(agentStatus.Timers) != 1 {
		t.Fatalf("agent status: %+v", agentStatus.Timers)
	}
	req := f.session(t, "requester")
	req.callToolError("sla_status", map[string]any{"ticket": created.Number})
	req.callToolError("sla_policies_list", map[string]any{})
}

func TestMCPSLAReport(t *testing.T) {
	e := newMCPEnv(t, "admin")
	var rep struct {
		AttainmentPercent float64        `json:"attainment_percent"`
		Running           int            `json:"running"`
		Aging             map[string]int `json:"aging"`
	}
	e.callTool("sla_report", map[string]any{"days": 7}, &rep)
	if rep.Aging == nil {
		t.Fatalf("report must carry aging buckets: %+v", rep)
	}
}
