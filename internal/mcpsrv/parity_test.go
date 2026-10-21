package mcpsrv

import (
	"context"
	"sort"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
)

// Parity contract, half one: every registered MCP tool must declare its REST
// counterpart in toolREST (or be a documented MCP-only helper). This is the
// test-side teeth of the repo rule "any user-visible capability adds the
// equivalent MCP tool the same day" — the day it lands, this fails if the
// REST twin was forgotten.

func TestEveryToolHasRESTCounterpart(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")

	res, err := admin.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, tool := range res.Tools {
		if _, _, ok := RESTCounterpart(tool.Name); !ok {
			missing = append(missing, tool.Name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("MCP tools without a REST counterpart in parity.go (add the entry AND the route): %v", missing)
	}
}

func TestNoStaleParityEntries(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")

	res, err := admin.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range res.Tools {
		seen[tool.Name] = true
	}
	var stale []string
	for tool := range ToolRESTMap() {
		if !seen[tool] {
			stale = append(stale, tool)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("parity.go maps %v, but those tools are not registered — remove the entry with the tool", stale)
	}
}

func TestEveryParityToolHasExplicitScope(t *testing.T) {
	var unclassified []string
	for tool := range ToolRESTMap() {
		_, protected := toolPermissions[tool]
		_, personal := personalTools[tool]
		if protected == personal {
			unclassified = append(unclassified, tool)
		}
	}
	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		t.Errorf("parity tools must be in exactly one of toolPermissions or personalTools: %v", unclassified)
	}
}

func TestSensitiveToolPermissions(t *testing.T) {
	for tool, want := range map[string]string{
		"audit_search":         authz.AuditRead,
		"audit_verify":         authz.AuditRead,
		"ci_relationships_add": authz.CMDBWrite,
	} {
		if got := toolPermissions[tool]; got != want {
			t.Errorf("%s permission = %q, want %q", tool, got, want)
		}
		if _, public := personalTools[tool]; public {
			t.Errorf("%s must not be classified as a personal tool", tool)
		}
	}
}
