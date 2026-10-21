package mcpsrv

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Day 12: golden-file pin of the complete MCP tool surface. Every agent out
// there conditions on tool names, descriptions, and JSON schemas; an
// accidental change to a struct field or a reworded description is a silent
// behavior change for those agents. This test demands a human review the
// diff: when a schema change is intentional, regenerate deliberately with
//
//	UPDATE_GOLDEN=1 go test ./internal/mcpsrv -run TestMCPToolSchemaGolden
//
// and commit the golden delta alongside the code that changed it.
//
// The views are what a client actually receives on the wire (the SDK lands
// schemas as generic maps), so this pins marshaled JSON — map keys sort, so
// the file is stable across runs.
func TestMCPToolSchemaGolden(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")

	res, err := admin.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) < 60 {
		t.Fatalf("only %d tools registered; the fixture lost services", len(res.Tools))
	}
	tools := append([]*mcp.Tool(nil), res.Tools...)
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	got, err := json.MarshalIndent(struct {
		Tools []*mcp.Tool `json:"tools"`
	}{tools}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	const golden = "testdata/tools_golden.json"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Skipf("golden regenerated with %d tools", len(tools))
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("no golden file (%v); generate with UPDATE_GOLDEN=1", err)
	}
	if string(want) != string(got) {
		// Diff the names first: the common regressions are a tool appearing
		// or vanishing, which beats reading a 4k-line JSON diff.
		names := func(b []byte) map[string]bool {
			var s struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			_ = json.Unmarshal(b, &s)
			m := map[string]bool{}
			for _, tl := range s.Tools {
				m[tl.Name] = true
			}
			return m
		}
		g, w := names(got), names(want)
		for n := range w {
			if !g[n] {
				t.Errorf("tool %s disappeared from the surface", n)
			}
		}
		for n := range g {
			if !w[n] {
				t.Errorf("tool %s is new on the surface", n)
			}
		}
		t.Errorf("tool schemas diverge from %s — review with: diff <(jq . %s) <(cat current) then regenerate. (byte lengths %d vs %d)", golden, golden, len(got), len(want))
	}
}
