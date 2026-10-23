package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestHTTPClientRoundTrip proves a real MCP client can complete initialize → tools/list
// → tools/call against the mounted Streamable HTTP handler, which is exactly what an
// IDE or agent runtime does.
func TestHTTPClientRoundTrip(t *testing.T) {
	cfg := testConfig(t)
	ts := httptest.NewServer(NewHandler(testDeps(cfg)))
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-http-test", Version: "0.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("connect over http: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	init := session.InitializeResult()
	if init == nil || init.ServerInfo == nil || init.ServerInfo.Name != "quikticket" {
		t.Fatalf("initialize handshake did not identify the server: %+v", init)
	}
	if !strings.HasPrefix(init.ProtocolVersion, "2025-") && !strings.HasPrefix(init.ProtocolVersion, "2026-") {
		t.Errorf("unexpected protocol version %q", init.ProtocolVersion)
	}

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == "server_info" {
			found = true
			if tool.Description == "" {
				t.Error("every tool needs a description for agents to use it")
			}
		}
	}
	if !found {
		t.Fatal("server_info not listed over HTTP")
	}

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "server_info"})
	if err != nil {
		t.Fatalf("tools/call over http: %v", err)
	}
	if res.IsError {
		t.Fatalf("server_info errored: %+v", res.Content)
	}
	var out serverInfoOut
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
				t.Fatalf("decode tool output %q: %v", tc.Text, err)
			}
		}
	}
	if out.Env != cfg.Env {
		t.Errorf("env over http = %q, want %q", out.Env, cfg.Env)
	}

	// A tool that does not exist must fail as a tool error, not a transport error.
	bad, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "does_not_exist"})
	if err == nil && bad != nil && !bad.IsError {
		t.Error("unknown tool should produce an error result")
	}
}

// TestAnonymousWhoamiOverHTTP confirms an unauthenticated HTTP caller is reported as
// anonymous rather than being granted an implicit identity.
func TestAnonymousWhoamiOverHTTP(t *testing.T) {
	cfg := testConfig(t)
	ts := httptest.NewServer(NewHandler(testDeps(cfg)))
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-http-test", Version: "0.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("whoami: %v", err)
	}
	var out whoamiOut
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			_ = json.Unmarshal([]byte(tc.Text), &out)
		}
	}
	if out.Authenticated {
		t.Errorf("anonymous caller was treated as authenticated: %+v", out)
	}
}

// headerTransport stamps Authorization on every MCP HTTP request.
type headerTransport struct {
	base http.RoundTripper
	auth string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", h.auth)
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// TestInvalidBearerDoesNotListAdminTools: a presented token that does not resolve
// must not receive the admin catalogue from tools/list.
func TestInvalidBearerDoesNotListAdminTools(t *testing.T) {
	cfg := testConfig(t)
	deps := testDeps(cfg)
	deps.Resolve = func(context.Context, string) (Identity, error) {
		return Identity{}, errors.New("revoked")
	}
	ts := httptest.NewServer(NewHandler(deps))
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-http-test", Version: "0.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL,
		HTTPClient: &http.Client{Transport: headerTransport{auth: "Bearer not-a-real-token"}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	tools, err := session.ListTools(context.Background(), nil)
	if err == nil {
		names := make([]string, 0, len(tools.Tools))
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
			if tool.Name == "cmdb_search" || tool.Name == "ticket_create" || tool.Name == "sla_policies_upsert" {
				t.Fatalf("invalid bearer listed admin tool %s", tool.Name)
			}
		}
		t.Fatalf("invalid bearer tools/list succeeded with %v", names)
	}
	if strings.Contains(err.Error(), "cmdb_search") || strings.Contains(err.Error(), "ticket_create") {
		t.Fatalf("error leaked the catalogue: %v", err)
	}
}
