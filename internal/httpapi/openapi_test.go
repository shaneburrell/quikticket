package httpapi

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/openapi"
)

// The embedded contract must ship valid and cheap to re-fetch. Deep schema
// validation happens in CI against the same file this handler serves.
func TestOpenAPIEndpoint(t *testing.T) {
	srv := &Server{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	call := func(ifNoneMatch string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/v1/openapi.yaml", nil)
		if ifNoneMatch != "" {
			r.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		srv.handleOpenAPI(rec, r)
		return rec
	}

	rec := call("")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/yaml") {
		t.Errorf("content-type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "---\nopenapi: 3.1.0") {
		t.Error("embedded spec does not open with the 3.1 declaration")
	}
	if !strings.Contains(body, "/tickets/{id}/transition") {
		t.Error("spec is missing a known path")
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || len(etag) != 66 {
		t.Fatalf("etag looks wrong: %s", etag)
	}
	if rec2 := call(etag); rec2.Code != http.StatusNotModified || rec2.Body.Len() != 0 {
		t.Errorf("conditional revalidation: %d, %d bytes", rec2.Code, rec2.Body.Len())
	}
	// guard: the embedded file is actually the repo file (go:embed kept in sync)
	if !bytes.Contains(rec.Body.Bytes(), []byte("AI-first ITSM platform")) {
		t.Error("unexpected embedded content")
	}
}

func TestOpenAPICoversVersionedRouter(t *testing.T) {
	metrics := NewMetrics()
	cfg := &config.Config{PublicURL: "http://localhost:8080"}
	cfg.MCP.Enabled = true
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := &Server{
		Cfg:     cfg,
		Logger:  logger,
		Metrics: metrics,
		Reg:     metrics.Registry,
		Audit:   audit.New(cfg, nil, logger),
	}
	router, ok := NewRouter(srv).(chi.Routes)
	if !ok {
		t.Fatal("router is not chi-walkable")
	}

	// Operational probes are intentionally not part of the customer API
	// contract. Keep the exemption explicit so no business route can hide here.
	internalProbes := map[string]struct{}{
		"/healthz": {},
		"/readyz":  {},
		"/metrics": {},
	}
	// These are host-level protocol surfaces, not operations on the
	// versioned REST server declared by this document.
	hostProtocolRoutes := map[string]struct{}{
		"/version":                              {},
		"/mcp":                                  {},
		"/mcp/*":                                {},
		"/.well-known/oauth-protected-resource": {},
	}
	live := map[string]struct{}{}
	var unexpectedHostRoutes []string
	if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		operation := method + " " + route
		if _, internal := internalProbes[route]; internal {
			return nil
		}
		if _, protocol := hostProtocolRoutes[route]; protocol {
			return nil
		}
		if !strings.HasPrefix(route, "/api/v1/") {
			unexpectedHostRoutes = append(unexpectedHostRoutes, operation)
			return nil
		}
		live[method+" "+strings.TrimPrefix(route, "/api/v1")] = struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(unexpectedHostRoutes) > 0 {
		sort.Strings(unexpectedHostRoutes)
		t.Fatalf("host routes need an explicit protocol/probe classification: %v", unexpectedHostRoutes)
	}

	documented := openAPIOperations(t, openapi.Spec)
	var missing, stale []string
	for operation := range live {
		if _, ok := documented[operation]; !ok {
			missing = append(missing, operation)
		}
	}
	for operation := range documented {
		if _, ok := live[operation]; !ok {
			stale = append(stale, operation)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 || len(stale) > 0 {
		t.Fatalf("OpenAPI/router operation drift:\n  missing from spec: %v\n  absent from router: %v", missing, stale)
	}
}

func openAPIOperations(t *testing.T, spec []byte) map[string]struct{} {
	t.Helper()
	operations := map[string]struct{}{}
	methods := map[string]string{
		"get:": "GET", "post:": "POST", "put:": "PUT",
		"patch:": "PATCH", "delete:": "DELETE",
	}
	inPaths := false
	currentPath := ""
	scanner := bufio.NewScanner(bytes.NewReader(spec))
	for scanner.Scan() {
		line := scanner.Text()
		switch line {
		case "paths:":
			inPaths = true
			continue
		case "components:":
			inPaths = false
		}
		if !inPaths {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(line, "  /") && strings.HasSuffix(trimmed, ":") {
			currentPath = strings.TrimSuffix(trimmed, ":")
			continue
		}
		if currentPath == "" || !strings.HasPrefix(line, "    ") {
			continue
		}
		for token, method := range methods {
			if strings.HasPrefix(trimmed, token) {
				operations[method+" "+currentPath] = struct{}{}
				break
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return operations
}
