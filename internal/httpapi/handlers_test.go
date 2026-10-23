package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
)

// newTestServer returns a router wired to the database from QUIK_DATABASE_URL, or skips
// the test when no database is available. The compose stack on :5433 is the usual target.
func newTestServer(t *testing.T) http.Handler {
	t.Helper()

	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; start `docker compose up -d db` to run API tests")
	}

	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.LogLevel = "error"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatalf("db.Wait: %v", err)
	}
	t.Cleanup(pool.Close)

	metrics := NewMetrics()
	srv := &Server{Cfg: cfg, Pool: pool, Logger: logger, Reg: metrics.Registry, Metrics: metrics}
	return NewRouter(srv)
}

func get(t *testing.T, h http.Handler, path string) (*http.Response, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	resp := rec.Result()
	body := map[string]any{}
	raw, _ := io.ReadAll(resp.Body)
	defer resp.Body.Close()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("GET %s returned non-JSON body: %s", path, raw)
		}
	}
	return resp, body
}

func TestOpsEndpoints(t *testing.T) {
	h := newTestServer(t)

	resp, body := get(t, h, "/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d", resp.StatusCode)
	}
	if body["status"] != "ok" {
		t.Errorf("healthz body = %v", body)
	}

	resp, body = get(t, h, "/readyz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz status = %d (is the database up?)", resp.StatusCode)
	}
	if deps, ok := body["dependencies"].(map[string]any); !ok || deps["postgres"] != "ok" {
		t.Errorf("readyz dependencies = %v", body["dependencies"])
	}

	resp, body = get(t, h, "/version")
	if resp.StatusCode != http.StatusOK || body["go"] == nil {
		t.Errorf("version = %v (status %d)", body, resp.StatusCode)
	}

	resp, body = get(t, h, "/api/v1/stats")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats status = %d", resp.StatusCode)
	}
	if _, ok := body["postgres"]; !ok {
		t.Errorf("stats missing postgres version: %v", body)
	}
}

func TestRequestIDAndSecurityHeaders(t *testing.T) {
	h := newTestServer(t)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	resp := rec.Result()

	if resp.Header.Get("X-Request-Id") == "" {
		t.Error("X-Request-Id header missing")
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestTrustedRequestIDEchoedBack(t *testing.T) {
	// httptest's default peer is 192.0.2.1. Only that proxy may supply the id.
	t.Setenv("QUIK_TRUSTED_PROXIES", "192.0.2.1")
	h := newTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-Id", "abc123456789")
	h.ServeHTTP(rec, req)

	if got := rec.Result().Header.Get("X-Request-Id"); got != "abc123456789" {
		t.Errorf("request id = %q, want the trusted proxy's value back", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "198.51.100.8:9"
	req.Header.Set("X-Request-Id", "spoofed-request-id")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Result().Header.Get("X-Request-Id"); got == "spoofed-request-id" {
		t.Fatal("an untrusted peer must not supply the request id")
	}
}

func TestUnknownRouteIsProblemJSON(t *testing.T) {
	h := newTestServer(t)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nope", nil))
	resp := rec.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "problem+json") {
		t.Errorf("content-type = %q, want application/problem+json", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	defer resp.Body.Close()
	var problem map[string]any
	if err := json.Unmarshal(raw, &problem); err != nil {
		t.Fatalf("problem body is not JSON: %s", raw)
	}
	if problem["code"] != "not_found" || problem["request_id"] == "" {
		t.Errorf("problem payload = %v", problem)
	}
}

func TestMetricsExposed(t *testing.T) {
	h := newTestServer(t)

	// Generate one request so the counter has a series, then scrape.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Result().StatusCode)
	}
	body := rec.Body.String()
	for _, want := range []string{"quikticket_http_requests_total", "quikticket_probe_success"} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %s", want)
		}
	}
}

func TestReadyFailsClosedWhenPoolDead(t *testing.T) {
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Point a second pool at a port nothing listens on and confirm readiness reports 503.
	bad := *cfg
	bad.DatabaseURL = "postgres://quikticket:quikticket@127.0.0.1:1/quikticket?sslmode=disable&pool_max_conns=1"
	pool, err := db.Open(context.Background(), &bad)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	metrics := NewMetrics()
	srv := &Server{Cfg: cfg, Pool: pool, Logger: logger, Reg: metrics.Registry, Metrics: metrics}
	rec := httptest.NewRecorder()
	NewRouter(srv).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Result().StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 when the database is unreachable", rec.Result().StatusCode)
	}
}
