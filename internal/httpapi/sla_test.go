package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The SLA REST surface: staff-readable, manager-writable, and every read of a
// ticket's timers is guarded like the ticket itself.
func TestSLAREST(t *testing.T) {
	r := newRoutingHarness(t)

	rec := r.doAs(t, "admin", "PUT", "/api/v1/sla/calendars/8x5", map[string]any{
		"timezone": "UTC",
		"hours": map[string]any{
			"mon": []map[string]string{{"start": "08:00", "end": "17:00"}},
			"fri": []map[string]string{{"start": "08:00", "end": "17:00"}},
		},
		"exceptions": []map[string]any{{"day": "2026-12-25", "name": "Christmas"}},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("calendar: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	rec = r.doAs(t, "admin", "PUT", "/api/v1/sla/policies/crit", map[string]any{
		"sort":                   10,
		"conditions":             []map[string]any{{"field": "priority", "op": "eq", "value": "critical"}},
		"calendar":               "8x5",
		"first_response_minutes": 60,
		"resolution_minutes":     240,
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("policy: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// a policy without a single target is an obvious operator typo → 400
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/sla/policies/empty", map[string]any{}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("targetless policy must be 400, got %d", rec.Result().StatusCode)
	}
	// a calendar with nonsense hours never lands
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/sla/calendars/bad", map[string]any{
		"hours": map[string]any{"mon": []map[string]string{{"start": "17:00", "end": "08:00"}}},
	}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("inverted hours must be 400, got %d", rec.Result().StatusCode)
	}

	// read matrix: agent reads, requester cannot; writes need the manager hat
	if rec = r.doAs(t, "agent", "GET", "/api/v1/sla/policies", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("agent read policies: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "requester", "GET", "/api/v1/sla/policies", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester read policies must be 403, got %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "PUT", "/api/v1/sla/policies/rogue", map[string]any{"first_response_minutes": 1}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent write policy must be 403, got %d", rec.Result().StatusCode)
	}

	// a matched ticket grows timers, visible through the ticket-scoped route
	rec = r.doAs(t, "requester", "POST", "/api/v1/tickets", map[string]any{
		"type": "incident", "title": "VPN is down for the whole floor",
		"priority": "critical", "requester_id": r.th.requesterID,
	})
	if rec.Result().StatusCode != http.StatusCreated && rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("create ticket: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	num := decode(t, rec)["number"].(string)

	rec = r.doAs(t, "agent", "GET", "/api/v1/tickets/"+num+"/sla", nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("ticket sla: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var body struct {
		Timers []map[string]any `json:"timers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Timers) != 2 {
		t.Fatalf("critical must gain first_response + resolution timers, got %d", len(body.Timers))
	}
	// the requester cannot peek at internal SLA machinery
	if rec = r.doAs(t, "requester", "GET", "/api/v1/tickets/"+num+"/sla", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester ticket sla must be 403, got %d", rec.Result().StatusCode)
	}

	if rec = r.doAs(t, "admin", "GET", "/api/v1/sla/report?days=1", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("report: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "admin", "POST", "/api/v1/sla/recalc", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("recalc: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "POST", "/api/v1/sla/recalc", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent recalc must be 403, got %d", rec.Result().StatusCode)
	}

	// delete flows
	rec = r.doAs(t, "admin", "GET", "/api/v1/sla/policies", nil)
	var list struct {
		Policies []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"policies"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	var id string
	for _, p := range list.Policies {
		if p.Name == "crit" {
			id = p.ID
		}
	}
	if id == "" {
		t.Fatal("crit policy missing from list")
	}
	if rec = r.doAs(t, "admin", "DELETE", "/api/v1/sla/policies/"+id, nil); rec.Result().StatusCode != http.StatusNoContent {
		t.Fatalf("delete policy: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "admin", "DELETE", "/api/v1/sla/policies/"+id, nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("double delete must be 404, got %d", rec.Result().StatusCode)
	}
}
