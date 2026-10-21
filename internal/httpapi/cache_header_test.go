package httpapi

import (
	"net/http/httptest"
	"testing"
)

// Personalized API data must never reach a shared cache. The router now
// defaults every /api/v1 response to no-store; the one deliberately
// cacheable route (the OpenAPI spec, with its ETag) overwrites it.
func TestAPIDefaultsToNoStore(t *testing.T) {
	h := newTestServer(t)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/ping", nil))
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("/api/v1/ping Cache-Control = %q, want no-store (measured: header used to be absent entirely)", cc)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/openapi.yaml", nil))
	if cc := rec.Header().Get("Cache-Control"); cc == "no-store" || cc == "" {
		t.Errorf("openapi.yaml must keep its deliberate public cache header, got %q", cc)
	}
}
