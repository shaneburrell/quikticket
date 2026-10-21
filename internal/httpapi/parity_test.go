package httpapi

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/mcpsrv"
)

// Parity contract, half two: every REST operation that an MCP tool claims as
// its counterpart must actually be registered on the live router. A tool
// pointing at a renamed or deleted path is exactly the drift this catches —
// the agent surface would advertise a capability the API no longer has.
func TestMCPParityRoutesRegistered(t *testing.T) {
	h := newAuthHarness(t)
	router, ok := h.handler.(chi.Routes)
	if !ok {
		t.Fatal("router is not a chi.Routes; update this test's walk")
	}
	registered := map[string]bool{}
	if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(registered) < 100 {
		t.Fatalf("only %d routes walked; the harness router lost mounts", len(registered))
	}

	var missing []string
	for tool, spec := range mcpsrv.ToolRESTMap() {
		method, path := splitMethodPath(spec)
		target := "/api/v1" + path
		if strings.HasPrefix(path, "//") { // host-root escape hatch (see parity.go)
			target = path[1:]
		}
		if !registered[method+" "+target] {
			missing = append(missing, tool+" → "+method+" "+target)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("MCP tools whose REST twin is not registered:\n%s", joinLines(missing))
	}
}

func splitMethodPath(spec string) (string, string) {
	for i := 0; i < len(spec); i++ {
		if spec[i] == ' ' {
			return spec[:i], spec[i+1:]
		}
	}
	return "", spec
}

func joinLines(v []string) string {
	out := ""
	for _, s := range v {
		out += "\n  " + s
	}
	return out
}
