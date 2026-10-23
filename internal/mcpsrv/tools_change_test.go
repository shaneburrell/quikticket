package mcpsrv

import (
	"strings"
	"testing"
	"time"
)

// Day-7 parity: everything the change REST surface can do, an agent can do
// through MCP with the same token's permissions — including the acceptance
// flow of a change waiting in, and clearing, the CAB.

func TestMCPChangeAcceptanceFlow(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")
	agent := f.session(t, "agent")

	// templates are readable by any change:read holder
	var models modelsOut
	agent.callTool("change_models_list", map[string]any{}, &models)

	// low-risk change: the CAB step is the agent peer review; submit as admin
	// so nobody self-approves
	admin.callTool("change_create", map[string]any{
		"short_description":   "Rotate session signing keys",
		"risk":                "low",
		"impact":              "low",
		"implementation_plan": "rotate via automation, restart auth",
		"backout_plan":        "previous key stays valid 24h",
		"scheduled_start":     time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
		"scheduled_end":       time.Now().UTC().Add(20 * time.Minute).Format(time.RFC3339),
	}, &changeView{})
	admin.callTool("change_submit_for_approval", map[string]any{"change": "CHG-1001"}, &changeView{})

	// the agent sees the CAB item in their inbox and can clear it
	var pend approvalsOut
	agent.callTool("approvals_pending", map[string]any{}, &pend)
	if len(pend.Approvals) != 1 || !strings.Contains(pend.Approvals[0].Subject, "Rotate session signing keys") {
		t.Fatalf("agent pending approvals: %+v", pend.Approvals)
	}
	var ap approvalOut
	agent.callTool("change_approve", map[string]any{"change": "CHG-1001", "comment": "peer ok"}, &ap)
	if ap.Outcome != "approved" {
		t.Fatalf("approve outcome: %+v", ap)
	}

	// approved → implement is allowed for admin (change:implement)
	var implemented changeView
	admin.callTool("change_transition", map[string]any{"change": "CHG-1001", "to": "implement"}, &implemented)
	if implemented.State != "implement" {
		t.Fatalf("implement: %+v", implemented)
	}
	// closing early (skipping verify/review) is refused and explained
	if text := admin.callToolError("change_transition", map[string]any{"change": "CHG-1001", "to": "closed"}); !strings.Contains(text, "implement") {
		t.Fatalf("illegal transition should explain: %s", text)
	}
	admin.callTool("change_transition", map[string]any{"change": "CHG-1001", "to": "verify"}, &changeView{})
	admin.callTool("change_transition", map[string]any{"change": "CHG-1001", "to": "review"}, &changeView{})
	if text := admin.callToolError("change_transition", map[string]any{"change": "CHG-1001", "to": "closed"}); !strings.Contains(text, "review") {
		t.Fatalf("close needs a PIR note: %s", text)
	}
	var closed changeView
	admin.callTool("change_transition", map[string]any{"change": "CHG-1001", "to": "closed", "notes": "clean rotation"}, &closed)
	if closed.State != "closed" {
		t.Fatalf("close: %+v", closed)
	}

	// self-submission auto-skips the sole candidate: the agent submitting an
	// agent-review change clears the step at submit time
	agent.callTool("change_create", map[string]any{
		"short_description": "Tweak banner copy", "risk": "low", "impact": "low",
		"implementation_plan": "cms edit", "backout_plan": "cms revert",
	}, &changeView{})
	var selfchange changeView
	agent.callTool("change_submit_for_approval", map[string]any{"change": "CHG-1002"}, &selfchange)
	if selfchange.State != "approve" {
		t.Fatalf("self-approved change: %+v", selfchange)
	}
	// the sole-candidate step skipped itself at submit, so there is nothing
	// left to decide — and the tool says so plainly.
	if text := agent.callToolError("change_approve", map[string]any{"change": "CHG-1002"}); !strings.Contains(text, "no active") {
		t.Fatalf("self-approved change should have nothing to decide: %s", text)
	}
}

func TestMCPChangeRejectionAndConflicts(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")
	agent := f.session(t, "agent")

	// a risk-high change builds manager steps; the agent is not a candidate
	admin.callTool("change_create", map[string]any{
		"short_description": "Core switch firmware", "risk": "high", "impact": "high",
		"implementation_plan": "tftp the new firmware", "backout_plan": "rollback slot",
	}, &changeView{})
	admin.callTool("change_submit_for_approval", map[string]any{"change": "CHG-1001"}, &changeView{})
	if text := agent.callToolError("change_approve", map[string]any{"change": "CHG-1001"}); !strings.Contains(text, "only") {
		t.Fatalf("non-candidate should be told whose step it is: %s", text)
	}

	// scheduling stores the (empty) conflict scan so the UI has something to show
	start := "2030-03-01T02:00:00Z"
	end := "2030-03-01T04:00:00Z"
	var sched changeView
	admin.callTool("change_schedule", map[string]any{"change": "CHG-1001",
		"scheduled_start": start, "scheduled_end": end}, &sched)
	var conf conflictOut
	admin.callTool("change_conflicts", map[string]any{"change": "CHG-1001"}, &conf)
	if conf.Windows == nil {
		t.Fatal("windows must serialize as [] not null")
	}

	// an emergency on a CI can be rejected back to assess by the manager —
	// no manager session exists here, so drive rejection through admin's
	// escalation-free path instead: cancel voids the request.
	admin.callTool("change_transition", map[string]any{"change": "CHG-1001", "to": "cancelled"}, &changeView{})
	var after changeView
	admin.callTool("change_get", map[string]any{"ref": "CHG-1001"}, &after)
	if after.State != "cancelled" {
		t.Fatalf("cancel: %+v", after)
	}
	// change_search finds nothing active any more
	var search changeSearchOut
	admin.callTool("change_search", map[string]any{"state": "cancelled"}, &search)
	if search.Total != 1 || search.Changes[0].Number != "CHG-1001" {
		t.Fatalf("search: %+v", search)
	}
}

func TestMCPChangePermissionMatrix(t *testing.T) {
	f := newMCPFixture(t)
	req := f.session(t, "requester")
	if text := req.callToolError("change_create", map[string]any{"short_description": "x"}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester create: %s", text)
	}
	if text := req.callToolError("change_search", map[string]any{}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester search: %s", text)
	}
	if text := req.callToolError("change_models_list", map[string]any{}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester models: %s", text)
	}
	// but anyone signed-in may peek at their own approval inbox
	var out approvalsOut
	req.callTool("approvals_pending", map[string]any{}, &out)
	if out.Approvals == nil {
		t.Fatal("approvals must serialize as [] not null")
	}
}
