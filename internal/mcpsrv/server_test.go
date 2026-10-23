package mcpsrv

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testDeps builds the minimal dependency set for the tools under test: no identity
// resolver, so anonymous behaviour is what gets exercised.
func testDeps(cfg *config.Config) Deps {
	return Deps{Logger: testLogger(), Cfg: cfg}
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("QUIK_DATABASE_URL", "postgres://u:p@localhost:5432/qt")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

// connectInMemory wires an MCP client and server together without a socket.
func connectInMemory(t *testing.T, cfg *config.Config) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	server := Build(testDeps(cfg))
	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-test", Version: "0.0.0"}, nil)

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callToolJSON(t *testing.T, session *mcp.ClientSession, tool string, out any) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("tool %s returned an error result: %+v", tool, res.Content)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatalf("tool %s returned non-JSON %q: %v", tool, text, err)
	}
}

func TestToolSurfaceExposed(t *testing.T) {
	session := connectInMemory(t, testConfig(t))

	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"server_info", "whoami"} {
		if !names[want] {
			t.Errorf("tool %q missing from MCP surface (have %v)", want, names)
		}
	}
}

func TestNewDepsBuildsCompleteTransportSurface(t *testing.T) {
	cfg := testConfig(t)
	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	deps := NewDeps(cfg, pool, testLogger())
	missing := []string{}
	check := func(name string, present bool) {
		t.Helper()
		if !present {
			missing = append(missing, name)
		}
	}
	check("tickets", deps.Tickets != nil)
	check("routing", deps.Routing != nil)
	check("notify", deps.Notify != nil)
	check("sla", deps.SLA != nil)
	check("cmdb", deps.CMDB != nil)
	check("change", deps.Change != nil)
	check("problem", deps.Problem != nil)
	check("oncall", deps.Oncall != nil)
	check("email", deps.EmailIn != nil)
	check("imports", deps.Imports != nil)
	check("export", deps.Export != nil)
	check("onboarding", deps.Onboarding != nil)
	check("features", deps.Features != nil)
	check("catalog", deps.Catalog != nil)
	check("kb", deps.KB != nil)
	check("ai", deps.AI != nil)
	check("reports", deps.Reports != nil)
	check("audit", deps.Audit != nil)
	check("profile", deps.Profile != nil)
	check("workflow", deps.Workflow != nil)
	if len(missing) > 0 {
		t.Fatalf("shared MCP dependency builder omitted: %v", missing)
	}
	workflow, workflowOK := deps.Workflow.(*tickets.Service)
	ticketSvc, ticketsOK := deps.Tickets.(*tickets.Service)
	if !workflowOK || !ticketsOK || workflow != ticketSvc {
		t.Error("workflow tools must reuse the audited tickets service")
	}
}

func TestServerInfoTool(t *testing.T) {
	cfg := testConfig(t)
	session := connectInMemory(t, cfg)

	var out serverInfoOut
	callToolJSON(t, session, "server_info", &out)
	if out.Env != cfg.Env {
		t.Errorf("env = %q, want %q", out.Env, cfg.Env)
	}
	if !out.ProtocolOK {
		t.Error("server_info should report protocol_ok")
	}
	if len(out.Modules) == 0 {
		t.Error("server_info should list modules")
	}
}

func TestWhoamiAnonymous(t *testing.T) {
	session := connectInMemory(t, testConfig(t))

	var out whoamiOut
	callToolJSON(t, session, "whoami", &out)
	if out.Authenticated {
		t.Errorf("no credentials were supplied, but whoami reported %+v", out)
	}
}

func TestHTTPEndpointRejectsAnonymousWhenRequired(t *testing.T) {
	cfg := testConfig(t)
	cfg.MCP.RequireToken = true
	handler := NewHandler(testDeps(cfg))

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Error("401 should include a WWW-Authenticate challenge")
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "problem+json") {
		t.Errorf("content-type = %q, want problem+json", rec.Header().Get("Content-Type"))
	}
}

func TestHTTPEndpointHandshake(t *testing.T) {
	// The Streamable HTTP transport must answer a real initialize request, which is
	// what every MCP client does first. This is the smoke test for the /mcp mount.
	cfg := testConfig(t)
	srv := httptest.NewServer(NewHandler(testDeps(cfg)))
	t.Cleanup(srv.Close)

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"quikticket-test","version":"0.0.0"}}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "quikticket") {
		t.Fatalf("initialize response missing server info: %s", raw)
	}
}

// TestToolCallDeniedWithoutPermission proves tools/call enforces the permission
// map. Knowing the tool name is not enough: a requester token cannot call cmdb_search.
func TestToolCallDeniedWithoutPermission(t *testing.T) {
	cfg := testConfig(t)
	actor := tenant.Actor{TenantID: "t", UserID: "u", Role: tenant.RoleRequester, Name: "req"}
	deps := testDeps(cfg)
	deps.StaticIdentity = &Identity{Actor: actor, Grant: authz.GrantFor(actor, nil)}

	ctx := context.Background()
	server := Build(deps)
	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-test", Version: "0.0.0"}, nil)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "cmdb_search",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("expected a permission denial, got %+v", res)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if !strings.Contains(text, "permission denied") {
		t.Fatalf("denial text = %q", text)
	}

	// Personal tools stay callable for the same token.
	info, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "server_info"})
	if err != nil {
		t.Fatalf("server_info: %v", err)
	}
	if info.IsError {
		t.Fatalf("server_info should not be permission-gated: %+v", info.Content)
	}
}
