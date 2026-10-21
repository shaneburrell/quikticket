package mcpsrv

import (
	"strings"
	"testing"
)

// The Day-6 acceptance line, asked the way an agent will ask it: build
// "Customer Portal → portal-app → postgres-primary" through the machine
// surface, then ask what breaks when the database dies.

func seedTypes(t *testing.T, e *mcpEnv) {
	t.Helper()
	for _, ty := range [][2]string{
		{"Service", "service"}, {"Application", "application"},
		{"Database", "database"}, {"Server", "hardware"},
	} {
		e.callTool("cmdb_type_upsert", map[string]any{"name": ty[0], "class": ty[1]}, &ciIDOut{})
	}
}

func TestMCPCMDBAcceptanceBlastRadius(t *testing.T) {
	e := newMCPEnv(t, "admin")
	seedTypes(t, e)

	e.callTool("ci_create_or_update", map[string]any{
		"name": "Customer Portal", "type": "Service", "criticality": "critical",
	}, &ciIDOut{})
	e.callTool("ci_create_or_update", map[string]any{
		"name": "portal-app", "type": "Application", "attributes": map[string]any{"version": "4.2"},
	}, &ciIDOut{})
	e.callTool("ci_create_or_update", map[string]any{
		"name": "postgres-primary", "type": "Database", "criticality": "critical",
	}, &ciIDOut{})
	e.callTool("ci_create_or_update", map[string]any{
		"name": "db-host01", "type": "Server",
	}, &ciIDOut{})

	for _, r := range [][3]string{
		{"Customer Portal", "depends_on", "portal-app"},
		{"portal-app", "depends_on", "postgres-primary"},
		{"postgres-primary", "runs_on", "db-host01"},
	} {
		e.callTool("ci_relationships_add", map[string]any{
			"source": r[0], "relation": r[1], "target": r[2],
		}, &ciIDOut{})
	}

	var hit cmdbImpactOut
	e.callTool("ci_impact_analysis", map[string]any{"ci": "postgres-primary"}, &hit)
	if len(hit.Impacts) != 2 {
		t.Fatalf("blast radius = %+v, want portal-app then Customer Portal", hit.Impacts)
	}
	if hit.Impacts[0].Name != "portal-app" || hit.Impacts[0].Depth != 1 || hit.Impacts[0].Breaks != "breaks" {
		t.Fatalf("depth 1: %+v", hit.Impacts[0])
	}
	if hit.Impacts[1].Name != "Customer Portal" || hit.Impacts[1].Depth != 2 {
		t.Fatalf("depth 2: %+v", hit.Impacts[1])
	}

	// the other direction answers "what does the database need"
	var deps cmdbImpactOut
	e.callTool("ci_impact_analysis", map[string]any{"ci": "postgres-primary", "direction": "dependencies"}, &deps)
	if len(deps.Impacts) != 1 || deps.Impacts[0].Name != "db-host01" {
		t.Fatalf("dependencies: %+v", deps.Impacts)
	}

	// a type the taxonomy does not know is refused with the list of known ones
	if text := e.callToolError("ci_create_or_update", map[string]any{
		"name": "ghost", "type": "Spectre",
	}); !strings.Contains(text, "Database") {
		t.Fatalf("unknown-type error should name known types: %s", text)
	}

	// create-or-update updates instead of colliding, keeping attributes
	e.callTool("ci_create_or_update", map[string]any{
		"name": "portal-app", "status": "in_maintenance",
	}, &ciIDOut{})
	var got ciGetOut
	e.callTool("ci_get", map[string]any{"ref": "portal-app"}, &got)
	if got.CI.Status != "in_maintenance" {
		t.Fatalf("update half of create_or_update failed: %+v", got.CI)
	}
	if attrs, ok := got.CI.Attributes.(map[string]any); !ok || attrs["version"] != "4.2" {
		t.Fatalf("attributes should survive a field-only update: %#v", got.CI.Attributes)
	}
	// ci_get carries the relationship list in both directions
	if len(got.Relationships) != 2 {
		t.Fatalf("portal-app rels = %+v, want in + out", got.Relationships)
	}

	// the graph feeds a visualizer: 4 nodes, 3 edges
	var graph cmdbGraphOut
	e.callTool("service_map", map[string]any{}, &graph)
	if len(graph.CIs) != 4 || len(graph.Relationships) != 3 {
		t.Fatalf("graph: %d cis %d rels", len(graph.CIs), len(graph.Relationships))
	}

	// a cycle closes over the same walk the tools opened
	if text := e.callToolError("ci_relationships_add", map[string]any{
		"source": "postgres-primary", "relation": "depends_on", "target": "Customer Portal",
	}); !strings.Contains(strings.ToLower(text), "cycle") {
		t.Fatalf("cycle should be explained: %s", text)
	}
}

func TestMCPCMDBDiscoveryAndSearch(t *testing.T) {
	e := newMCPEnv(t, "admin") // admin carries cmdb:sync

	// with an empty taxonomy every row fails on its own merits — a bad row
	// never sinks the batch, and the batch never invents types.
	var rep cmdbDiscoveryOut
	e.callTool("discovery_submit", map[string]any{"items": []map[string]any{
		{"sys_id": "s1", "name": "agent-box-1", "class": "hardware"},
		{"sys_id": "", "name": "no-id"},
	}}, &rep)
	if rep.Created+rep.Updated != 0 || len(rep.Errors) != 2 {
		t.Fatalf("empty taxonomy must reject both rows: %+v", rep)
	}

	e.callTool("cmdb_type_upsert", map[string]any{"name": "Server Type", "class": "hardware"}, &ciIDOut{})
	e.callTool("discovery_submit", map[string]any{"items": []map[string]any{
		{"sys_id": "s2", "name": "agent-box-2", "type": "Server Type", "attributes": map[string]any{"os": "ubuntu24"}},
	}}, &rep)
	if rep.Created != 1 || rep.Updated != 0 || len(rep.Errors) != 0 {
		t.Fatalf("report = %+v, want 1 created", rep)
	}

	// re-report counts as updated and merges attributes
	e.callTool("discovery_submit", map[string]any{"items": []map[string]any{
		{"sys_id": "s2", "name": "agent-box-2", "type": "Server Type", "attributes": map[string]any{"cpu": "8"}},
	}}, &rep)
	if rep.Updated != 1 || rep.Created != 0 {
		t.Fatalf("re-report should update: %+v", rep)
	}
	var found cmdbSearchOut
	e.callTool("cmdb_search", map[string]any{"q": "agent-box"}, &found)
	if found.Total != 1 || found.CIs[0].SysID != "s2" {
		t.Fatalf("search: %+v", found)
	}
	if found.CIs[0].Source != "discovery" {
		t.Fatalf("discovery provenance lost: %+v", found.CIs[0])
	}
	var detail ciGetOut
	e.callTool("ci_get", map[string]any{"ref": "s2"}, &detail)
	if attrs, ok := detail.CI.Attributes.(map[string]any); !ok || attrs["os"] == nil || attrs["cpu"] == nil {
		t.Fatalf("discovery attributes must merge: %#v", detail.CI.Attributes)
	}

	// assets ledger reads through the same view discipline
	var assets cmdbAssetsOut
	e.callTool("assets_search", map[string]any{}, &assets)
	if assets.Assets == nil || len(assets.Assets) != 0 {
		t.Fatalf("fresh tenant has no assets, and the field must still serialize: %+v", assets)
	}
}

func TestMCPCMDBPermissionMatrix(t *testing.T) {
	f := newMCPFixture(t)
	agent := f.session(t, "agent")
	agent.callTool("cmdb_type_upsert", map[string]any{"name": "Server", "class": "hardware"}, &ciIDOut{})
	agent.callTool("ci_create_or_update", map[string]any{"name": "solo", "type": "Server"}, &ciIDOut{})

	// requester: no CMDB surface at all
	req := f.session(t, "requester")
	if text := req.callToolError("cmdb_search", map[string]any{}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester search: %s", text)
	}
	if text := req.callToolError("ci_get", map[string]any{"ref": "solo"}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester ci_get: %s", text)
	}
	if text := req.callToolError("ci_impact_analysis", map[string]any{"ci": "solo"}); !strings.Contains(text, "permission denied") {
		t.Fatalf("requester impact: %s", text)
	}

	// agent: registry yes, discovery no (cmdb:sync is an agent-token job)
	if text := agent.callToolError("discovery_submit", map[string]any{"items": []map[string]any{
		{"sys_id": "rogue", "name": "rogue", "type": "Server"},
	}}); !strings.Contains(text, "permission denied") {
		t.Fatalf("agent discovery must be denied: %s", text)
	}
	var out cmdbSearchOut
	agent.callTool("cmdb_search", map[string]any{}, &out)
	if out.Total != 1 || out.CIs[0].Name != "solo" {
		t.Fatalf("agent search: %+v", out)
	}
}
