package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The CMDB REST surface end to end: taxonomy → registry → graph → blast radius
// → windows/assets/discovery, with the requester shut out of the registry and
// the discovery door guarded by cmdb:sync.
func TestCMDBREST(t *testing.T) {
	r := newRoutingHarness(t)

	if rec := r.doAs(t, "admin", "PUT", "/api/v1/cmdb/types/Server", map[string]any{"class": "hardware"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("type: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec := r.doAs(t, "admin", "PUT", "/api/v1/cmdb/types/Balancer", map[string]any{"class": "network"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	// unknown class is a 400 with the enum in the message
	if rec := r.doAs(t, "admin", "PUT", "/api/v1/cmdb/types/Toaster", map[string]any{"class": "appliance"}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("bad class must be 400, got %d", rec.Result().StatusCode)
	}

	cis := []map[string]any{
		{"name": "Customer Portal", "type": "Server", "criticality": "critical"},
		{"name": "portal-app", "type": "Server", "criticality": "high",
			"attributes": map[string]any{"version": "4.2"}},
		{"name": "db-01", "type": "Server", "criticality": "critical"},
	}
	for _, ci := range cis {
		if rec := r.doAs(t, "admin", "POST", "/api/v1/cmdb/cis", ci); rec.Result().StatusCode != http.StatusCreated {
			t.Fatalf("create %v: %d %s", ci["name"], rec.Result().StatusCode, rec.Body.String())
		}
	}
	// duplicate name → 400, not 500
	if rec := r.doAs(t, "admin", "POST", "/api/v1/cmdb/cis", cis[0]); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate CI must be 400, got %d", rec.Result().StatusCode)
	}

	for _, rel := range [][3]string{
		{"portal-app", "depends_on", "db-01"},
		{"Customer Portal", "depends_on", "portal-app"},
	} {
		rec := r.doAs(t, "admin", "POST", "/api/v1/cmdb/relationships", map[string]any{
			"source": rel[0], "relation": rel[1], "target": rel[2]})
		if rec.Result().StatusCode != http.StatusOK {
			t.Fatalf("rel %v: %d %s", rel, rec.Result().StatusCode, rec.Body.String())
		}
	}
	// closing the cycle is a 400
	if rec := r.doAs(t, "admin", "POST", "/api/v1/cmdb/relationships", map[string]any{
		"source": "db-01", "relation": "depends_on", "target": "Customer Portal",
	}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("cycle must be 400, got %d", rec.Result().StatusCode)
	}

	// blast radius from the database: both consumers, correctly labelled.
	rec := r.doAs(t, "agent", "GET", "/api/v1/cmdb/impact/db-01", nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("impact: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var imp struct {
		Impacts []struct {
			Name   string `json:"name"`
			Depth  int    `json:"depth"`
			Breaks string `json:"breaks"`
		} `json:"impacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &imp); err != nil {
		t.Fatal(err)
	}
	if len(imp.Impacts) != 2 {
		t.Fatalf("blast radius = %+v, want portal-app + Customer Portal", imp.Impacts)
	}
	if imp.Impacts[0].Name != "portal-app" || imp.Impacts[0].Depth != 1 ||
		imp.Impacts[1].Name != "Customer Portal" || imp.Impacts[1].Depth != 2 {
		t.Fatalf("blast radius order/depth wrong: %+v", imp.Impacts)
	}
	for _, row := range imp.Impacts {
		if row.Breaks != "breaks" {
			t.Fatalf("row %q should break: %+v", row.Name, row)
		}
	}

	// search + get-by-name round trip
	if rec = r.doAs(t, "agent", "GET", "/api/v1/cmdb/cis?q=portal", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else if body := decode(t, rec); body["total"].(float64) != 2 {
		t.Fatalf("search total = %v, want 2 (portal-app + Customer Portal)", body["total"])
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/cmdb/cis/Customer%20Portal", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("get by name: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/cmdb/cis/nope", nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("missing CI must be 404, got %d", rec.Result().StatusCode)
	}

	// graph shape
	if rec = r.doAs(t, "agent", "GET", "/api/v1/cmdb/graph", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else {
		var g map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &g)
		if len(g["cis"].([]any)) != 3 || len(g["relationships"].([]any)) != 2 {
			t.Fatalf("graph = %s", rec.Body.String())
		}
	}

	// windows + assets + discovery happy paths (admin has every permission)
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/cmdb/windows/patch", map[string]any{
		"start_at": "2026-11-01T02:00:00Z", "end_at": "2026-11-01T04:00:00Z",
		"ci_ids": []string{"db-01"},
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("window: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/cmdb/contracts/CT-9", map[string]any{
		"title": "Support", "vendor": "Dell", "kind": "support",
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("contract: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/cmdb/assets/AST-9", map[string]any{
		"name": "R760", "status": "deployed", "ci": "db-01", "contract": "CT-9",
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("asset: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "POST", "/api/v1/discovery/inventory", map[string]any{
		"items": []map[string]any{{"sys_id": "agent-1", "name": "boxed", "type": "Server"}},
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("discovery: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// permission matrix: requester sees no registry at all, and only a
	// cmdb:sync holder may submit inventory (agent is not one).
	if rec = r.doAs(t, "requester", "GET", "/api/v1/cmdb/cis", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester search must be 403, got %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "POST", "/api/v1/discovery/inventory", map[string]any{
		"items": []map[string]any{{"sys_id": "rogue", "name": "rogue", "type": "Server"}},
	}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent discovery must be 403, got %d", rec.Result().StatusCode)
	}
	// agent may still write the registry itself
	if rec = r.doAs(t, "agent", "POST", "/api/v1/cmdb/cis", map[string]any{
		"name": "agent-box", "type": "Server",
	}); rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("agent create: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// ticket ↔ CI on a real ticket
	rec = r.doAs(t, "requester", "POST", "/api/v1/tickets", map[string]any{
		"type": "incident", "title": "db is on fire", "priority": "critical",
		"requester_id": r.th.requesterID,
	})
	if rec.Result().StatusCode != http.StatusCreated && rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("ticket: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	num := decode(t, rec)["number"].(string)
	if rec = r.doAs(t, "agent", "POST", "/api/v1/tickets/"+num+"/cis", map[string]any{"ci": "db-01"}); rec.Result().StatusCode != http.StatusNoContent {
		t.Fatalf("link ci: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/cmdb/cis/db-01/tickets", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	} else if body := decode(t, rec); len(body["tickets"].([]any)) != 1 {
		t.Fatalf("ci tickets = %v", body["tickets"])
	}
	if rec = r.doAs(t, "agent", "DELETE", "/api/v1/tickets/"+num+"/cis/db-01", nil); rec.Result().StatusCode != http.StatusNoContent {
		t.Fatalf("unlink: %d", rec.Result().StatusCode)
	}

	// merge tool: the boxed duplicate folds into the manual CI
	if rec = r.doAs(t, "admin", "POST", "/api/v1/cmdb/cis/boxed/merge", map[string]any{"into": "db-01"}); rec.Result().StatusCode != http.StatusNoContent {
		t.Fatalf("merge: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "admin", "GET", "/api/v1/cmdb/cis/boxed", nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("merged CI must be gone, got %d", rec.Result().StatusCode)
	}
}
