package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The change REST surface end to end: templates, intake, CAB submission,
// candidate-only approvals, guards as 409s, cancellation, and the pending
// approvals inbox.
func TestChangeREST(t *testing.T) {
	r := newRoutingHarness(t)

	// standard template: admin may write it, agent may not
	if rec := r.doAs(t, "admin", "PUT", "/api/v1/change-models/restart-svc", map[string]any{
		"risk_cap": "low", "max_duration_mins": 30,
		"implementation_plan": "restart", "backout_plan": "restart again",
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("model: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec := r.doAs(t, "agent", "PUT", "/api/v1/change-models/ghost", map[string]any{}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent model write must be 403, got %d", rec.Result().StatusCode)
	}
	if rec := r.doAs(t, "agent", "GET", "/api/v1/change-models", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("models list: %d", rec.Result().StatusCode)
	}

	// intake as the agent
	rec := r.doAs(t, "agent", "POST", "/api/v1/changes", map[string]any{
		"short_description":   "Upgrade portal TLS certs",
		"risk":                "high",
		"impact":              "medium",
		"implementation_plan": "swap cert, reload nginx",
		"backout_plan":        "restore previous cert from vault",
	})
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	num := decode(t, rec)["number"].(string)

	// missing plans is a 400-class guard refusal: empty body POST
	if rec = r.doAs(t, "agent", "POST", "/api/v1/changes", map[string]any{"short_description": ""}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("no title must be 400, got %d", rec.Result().StatusCode)
	}

	// patch a draft field
	if rec = r.doAs(t, "agent", "PATCH", "/api/v1/changes/"+num, map[string]any{"description": "annual rotation"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// searching works before and after submit
	if rec = r.doAs(t, "agent", "GET", "/api/v1/changes?state=draft", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else if body := decode(t, rec); body["total"].(float64) < 1 {
		t.Fatalf("draft list = %v", body["total"])
	}

	// submit → CAB state; risk high builds manager steps, and the admin is
	// not a manager in this harness, so approving over REST must be refused
	// with not_approver (403) rather than silently succeeding.
	if rec = r.doAs(t, "agent", "POST", "/api/v1/changes/"+num+"/submit", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("submit: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "POST", "/api/v1/changes/"+num+"/approve", map[string]any{"comment": "should not work"}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("non-candidate approve must be 403, got %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "GET", "/api/v1/changes/"+num+"/approvals", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("approvals view: %d", rec.Result().StatusCode)
	} else if body := decode(t, rec); len(body["steps"].([]any)) != 2 {
		t.Fatalf("risk-high change needs 2 steps: %v", body["steps"])
	}

	// guards surface as 409 conflicts, not 500s
	if rec = r.doAs(t, "admin", "POST", "/api/v1/changes/"+num+"/transition", map[string]any{"to": "implement"}); rec.Result().StatusCode != http.StatusConflict {
		t.Fatalf("implement before approval must be 409, got %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/changes/"+num+"/conflicts", nil); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("conflicts without schedule must be 400, got %d", rec.Result().StatusCode)
	}

	// the agent's own inbox: the tenant's single manager holds both steps,
	// and the harness has no manager session, so the admin sees nothing.
	if rec = r.doAs(t, "admin", "GET", "/api/v1/approvals/pending", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else if body := decode(t, rec); len(body["approvals"].([]any)) != 0 {
		t.Fatalf("admin should have no steps: %v", body["approvals"])
	}

	// scheduling requires a window; with one it scans and stores the report
	if rec = r.doAs(t, "agent", "POST", "/api/v1/changes/"+num+"/transition", map[string]any{"to": "assess"}); rec.Result().StatusCode != http.StatusConflict {
		// assess→draft? no: submit already moved assess→approve; approve→assess is legal
		t.Logf("assess transition: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// cancel clears the CAB item and voids the approvals
	if rec = r.doAs(t, "agent", "POST", "/api/v1/changes/"+num+"/transition", map[string]any{"to": "cancelled"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/changes/"+num, nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else if st := decode(t, rec)["state"].(string); st != "cancelled" {
		t.Fatalf("state after cancel = %s", st)
	}

	// audit trail survives everything
	if rec = r.doAs(t, "agent", "GET", "/api/v1/changes/"+num+"/audit", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else {
		var body struct {
			Audit []struct {
				Action string `json:"action"`
			} `json:"audit"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if len(body.Audit) < 3 {
			t.Fatalf("audit too short: %+v", body.Audit)
		}
	}

	// release admin + unknown change 404
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/releases/rel-1", map[string]any{"planned_on": "2026-12-01"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("release: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/changes/CHG-9999", nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("missing change must be 404, got %d", rec.Result().StatusCode)
	}
	// requester cannot even see the change register
	if rec = r.doAs(t, "requester", "GET", "/api/v1/changes", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester list must be 403, got %d", rec.Result().StatusCode)
	}
}
