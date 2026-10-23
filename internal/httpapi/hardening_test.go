package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Day-9 hardening: token bucket math, the 429 contract, Idempotency-Key
// replay semantics, and ETag/If-Match on tickets.

func TestTokenBucketMath(t *testing.T) {
	l := newLimiter()
	t0 := time.Now()
	// burst of 3: three immediate allows, then blocked
	for i := 0; i < 3; i++ {
		if !l.allow("a", 1, 3, t0) {
			t.Fatalf("call %d should fit in the burst", i+1)
		}
	}
	if l.allow("a", 1, 3, t0) {
		t.Fatal("fourth immediate call must be limited")
	}
	// separate principals have separate buckets
	if !l.allow("b", 1, 3, t0) {
		t.Fatal("principal b has its own burst")
	}
	// refill: one token per second at rps=1
	if !l.allow("a", 1, 3, t0.Add(1*time.Second)) {
		t.Fatal("a full second of refill must pay for one call")
	}
	// never refills past the burst
	tok := l.buckets["a"]
	before := tok.tokens
	l.allow("a", 1, 3, t0.Add(time.Hour))
	if l.buckets["a"].tokens > 3 || l.buckets["a"].tokens <= before {
		t.Fatalf("refill must cap at burst: %v", l.buckets["a"].tokens)
	}
	// rps <= 0 disables: never denies, regardless of rate
	for i := 0; i < 100; i++ {
		if !l.allow("c", 0, 1, t0) {
			t.Fatal("rps=0 means unlimited")
		}
	}
}

func TestRateLimitMiddlewareContract(t *testing.T) {
	srv := &Server{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), limiter: newLimiter()}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	gate := srv.RateLimit(1, 2, RateKeyPrincipal)(inner)

	req := func(tokenID string) *httptest.ResponseRecorder {
		a := tenant.Actor{UserID: "u", TenantID: "t", TokenID: tokenID, Via: "token"}
		r := httptest.NewRequest("GET", "/api/v1/anything", nil).
			WithContext(tenant.WithActor(context.Background(), a))
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, r)
		return rec
	}
	if rec := req("tok-a"); rec.Code != 200 {
		t.Fatalf("first: %d", rec.Code)
	}
	if rec := req("tok-a"); rec.Code != 200 {
		t.Fatalf("second (burst): %d", rec.Code)
	}
	rec := req("tok-a")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third must be 429, got %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "1" {
		t.Error("429 must carry Retry-After")
	}
	var problem map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem["code"] != "rate_limited" {
		t.Fatalf("problem envelope expected, got %v", problem)
	}
	// a different token has its own budget
	if rec := req("tok-b"); rec.Code != 200 {
		t.Fatalf("different principal must not share the bucket: %d", rec.Code)
	}
}

// The idempotency middleware is exercised directly (no HTTP session) with the
// harness tenant so the FKs on the claim table are real.
func TestIdempotencyReplay(t *testing.T) {
	th := newTicketHarness(t)
	ctx := context.Background()
	var tenantID string
	if err := th.h.pool.QueryRow(ctx, `SELECT id FROM tenants WHERE slug = $1`, th.tenant).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Cfg: th.h.cfg, Pool: th.h.pool,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		limiter: newLimiter(),
	}
	calls := 0
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			a := tenant.Actor{UserID: th.agentID, TenantID: tenantID, Role: "agent", Via: "test"}
			next.ServeHTTP(w, req.WithContext(tenant.WithActor(req.Context(), a)))
		})
	})
	r.Use(srv.idempotency)
	r.Post("/probe", func(w http.ResponseWriter, req *http.Request) {
		calls++
		w.Header().Set("Location", "/probe/1")
		writeJSON(w, http.StatusCreated, map[string]any{"created": calls})
	})

	do := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/probe", nil)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// malformed key
	if rec := do("short"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short key: %d", rec.Code)
	}
	// first call runs
	first := do("probe-key-0001")
	if first.Code != http.StatusCreated || calls != 1 {
		t.Fatalf("first: code=%d calls=%d", first.Code, calls)
	}
	if first.Header().Get("Location") != "/probe/1" {
		t.Error("first response must pass through Location")
	}
	// replay: same answer, handler NOT re-run
	second := do("probe-key-0001")
	if second.Code != http.StatusCreated || calls != 1 {
		t.Fatalf("replay must not execute again: code=%d calls=%d", second.Code, calls)
	}
	if second.Body.String() != first.Body.String() {
		t.Fatalf("replay body differs: %s vs %s", second.Body, first.Body)
	}
	if second.Header().Get("Idempotent-Replay") != "true" {
		t.Error("replay must be marked")
	}
	// same key + path but a different payload is refused, not replayed
	mismatchReq := httptest.NewRequest("POST", "/probe?x=1", strings.NewReader(`{"different":true}`))
	mismatchReq.Header.Set("Idempotency-Key", "probe-key-0001")
	mismatch := httptest.NewRecorder()
	r.ServeHTTP(mismatch, mismatchReq)
	if mismatch.Code != http.StatusUnprocessableEntity || calls != 1 {
		t.Fatalf("payload mismatch: code=%d calls=%d body=%s", mismatch.Code, calls, mismatch.Body)
	}
	// a different key is a different request
	if rec := do("probe-key-0002"); rec.Code != http.StatusCreated || calls != 2 {
		t.Fatalf("second key: code=%d calls=%d", rec.Code, calls)
	}
	// a claim stuck in progress answers 409, it never double-executes
	if _, err := th.h.pool.Exec(ctx, `
		INSERT INTO idempotency_keys (tenant_id, actor_id, method, path, key)
		VALUES ($1, $2, 'POST', '/probe', 'stuck-key-0001')`, tenantID, th.agentID); err != nil {
		t.Fatal(err)
	}
	rec := do("stuck-key-0001")
	if rec.Code != http.StatusConflict || calls != 2 {
		t.Fatalf("in-progress claim: code=%d calls=%d", rec.Code, calls)
	}
}

// ETag rides the ticket GET; If-Match against a stale version is a 412, and
// against the live version the write goes through.
func TestTicketETagAndIfMatch(t *testing.T) {
	th := newTicketHarness(t)
	headers, cookies := th.session(t, th.agentEmail, th.agentPW)

	rec := th.h.do(http.MethodPost, "/api/v1/tickets",
		map[string]any{"type": "incident", "title": "etagged ticket", "description": "conditional write probe"},
		headers, cookies...)
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("create: %d", rec.Result().StatusCode)
	}
	var tk struct {
		ID   string `json:"id"`
		Etag string `json:"-"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}

	get := th.h.do(http.MethodGet, "/api/v1/tickets/"+tk.ID, nil, headers, cookies...)
	etag := get.Result().Header.Get("ETag")
	if etag == "" {
		t.Fatal("GET /tickets/{id} must return an ETag")
	}
	if etag != `W/"v1"` {
		t.Fatalf("fresh ticket etag: %s", etag)
	}

	// stale If-Match → 412, precondition_failed
	patch := func(ifMatch string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"title": "fresh title"})
		r := httptest.NewRequest(http.MethodPatch, "/api/v1/tickets/"+tk.ID, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		if ifMatch != "" {
			r.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		th.h.handler.ServeHTTP(rec, r)
		return rec
	}
	if rec := patch("9"); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: %d %s", rec.Code, rec.Body.String())
	}
	// version 1 is live → write lands and the ETag moves
	if rec := patch("1"); rec.Code != http.StatusOK {
		t.Fatalf("live If-Match: %d %s", rec.Code, rec.Body.String())
	}
	after := th.h.do(http.MethodGet, "/api/v1/tickets/"+tk.ID, nil, headers, cookies...)
	if got := after.Result().Header.Get("ETag"); got != `W/"v2"` {
		t.Fatalf("etag after write: %s", got)
	}
	// The weak ETag handed out by GET must feed straight back into If-Match:
	// a client should never have to strip our own quoting to write.
	if rec := patch(`W/"v1"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale weak-etag If-Match: %d %s", rec.Code, rec.Body.String())
	}
	if rec := patch(`W/"v2"`); rec.Code != http.StatusOK {
		t.Fatalf("live weak-etag If-Match: %d %s", rec.Code, rec.Body.String())
	}
	if rec := patch(`W/"junk"`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unparseable If-Match must be 400, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestDecodeJSONBodyTooLarge(t *testing.T) {
	body := bytes.Repeat([]byte("a"), (2<<20)+8)
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	w := httptest.NewRecorder()
	var out map[string]any
	if decodeJSON(w, r, &out) {
		t.Fatal("oversized JSON must be rejected")
	}
	assertBodyTooLarge(t, w)
}

func TestCSVBodyTooLarge(t *testing.T) {
	body := bytes.Repeat([]byte("a"), (1<<20)+8)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/imports/users", bytes.NewReader(body))
	w := httptest.NewRecorder()
	if _, ok := csvBody(w, r); ok {
		t.Fatal("oversized CSV must be rejected")
	}
	assertBodyTooLarge(t, w)
}

func TestRawUploadBodyTooLarge(t *testing.T) {
	// Raw attachment uploads pass r.Body (a MaxBytesReader from MaxBody) into
	// the service, which returns the reader error. The handler maps it with
	// writeTooLarge — exercise that path without a stored ticket.
	payload := bytes.Repeat([]byte("x"), 64)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tickets/1/attachments?filename=a.bin", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	limited := http.MaxBytesReader(w, r.Body, 16)
	_, err := io.ReadAll(limited)
	if !writeTooLarge(w, r, err) {
		t.Fatal("raw upload must map MaxBytesError to 413")
	}
	assertBodyTooLarge(t, w)
}

func assertBodyTooLarge(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "problem+json") {
		t.Fatalf("content-type %q", ct)
	}
	var problem map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem["code"] != "body_too_large" || problem["status"] != float64(http.StatusRequestEntityTooLarge) {
		t.Fatalf("problem = %v", problem)
	}
}

func TestQueryIntRejectsNonInteger(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/cis?limit=lots&offset=1", nil)
	w := httptest.NewRecorder()
	if _, ok := queryInt(w, r, "limit"); ok {
		t.Fatal("non-integer limit must fail")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d", w.Code)
	}
	var problem map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem["code"] != "invalid_filter" {
		t.Fatalf("code = %v", problem["code"])
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/api/v1/cis?offset=nope", nil)
	if _, ok := queryInt(w, r, "offset"); ok || w.Code != http.StatusBadRequest {
		t.Fatalf("offset status %d ok path", w.Code)
	}
}

func TestRealIPRightmostUntrustedHop(t *testing.T) {
	var got string
	h := RealIP([]string{"10.0.0.0/8"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.1.2.3:443"
	// Leftmost is spoofed. The rightmost trusted hop is the proxy; the client is 203.0.113.9.
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.9, 10.9.9.9")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got != "203.0.113.9:0" {
		t.Fatalf("client = %s, want 203.0.113.9:0", got)
	}

	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "198.51.100.4:1234"
	r.Header.Set("X-Forwarded-For", "1.1.1.1")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got != "198.51.100.4:1234" {
		t.Fatalf("untrusted peer must keep its address, got %s", got)
	}
}

func TestRequestIDOnlyFromTrustedProxy(t *testing.T) {
	var id string
	h := RequestID([]string{"10.0.0.0/8"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id = RequestIDFrom(r.Context())
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "198.51.100.4:1"
	r.Header.Set("X-Request-Id", "client-supplied-id")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if id == "client-supplied-id" || rec.Header().Get("X-Request-Id") == "client-supplied-id" {
		t.Fatal("untrusted peer must not set the request id")
	}

	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.5:1"
	r.Header.Set("X-Request-Id", "proxy-supplied-id")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if id != "proxy-supplied-id" || rec.Header().Get("X-Request-Id") != "proxy-supplied-id" {
		t.Fatalf("trusted proxy id = %q header %q", id, rec.Header().Get("X-Request-Id"))
	}
}

func TestPanicLogIncludesRequestID(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	h := RequestID(nil)(Recoverer(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})))
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	r.RemoteAddr = "127.0.0.1:1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	id := rec.Header().Get("X-Request-Id")
	if id == "" || !strings.Contains(buf.String(), id) {
		t.Fatalf("panic log %s missing request id %q", buf.String(), id)
	}
}

func TestAccessLogRedactsOIDCQuery(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	h := AccessLog(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=secret-code&state=secret-state&token=secret-token&access_token=secret-access&ok=1", nil)
	h.ServeHTTP(httptest.NewRecorder(), r)
	line := buf.String()
	for _, leak := range []string{"secret-code", "secret-state", "secret-token", "secret-access"} {
		if strings.Contains(line, leak) {
			t.Fatalf("query leaked %s: %s", leak, line)
		}
	}
	if !strings.Contains(line, "REDACTED") || !strings.Contains(line, "ok=1") {
		t.Fatalf("redacted query missing: %s", line)
	}
}

func TestStreamPathPrefix(t *testing.T) {
	if !streamPath("/api/v1/events/stream") || !streamPath("/api/v1/events/stream/extra") {
		t.Fatal("SSE paths must be prefix-matched")
	}
	if !streamPath("/mcp") || !streamPath("/mcp/message") {
		t.Fatal("/mcp streams must be exempt from gzip buffering")
	}
	if streamPath("/api/v1/events") || streamPath("/api/v1/tickets") {
		t.Fatal("non-stream paths must stay compressible")
	}
}

func TestRateBucketCap(t *testing.T) {
	l := newLimiter()
	t0 := time.Now()
	for i := 0; i < maxRateBuckets; i++ {
		if !l.allow(fmt.Sprintf("k%d", i), 1, 1, t0) {
			t.Fatalf("bucket %d should be admitted", i)
		}
	}
	if l.allow("overflow", 1, 1, t0) {
		t.Fatal("bucket map must not grow past the cap")
	}
	if len(l.buckets) > maxRateBuckets {
		t.Fatalf("len %d", len(l.buckets))
	}
}

func TestIdempotencyDoesNotTruncateClient(t *testing.T) {
	th := newTicketHarness(t)
	ctx := context.Background()
	var tenantID string
	if err := th.h.pool.QueryRow(ctx, `SELECT id FROM tenants WHERE slug = $1`, th.tenant).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Cfg: th.h.cfg, Pool: th.h.pool,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		limiter: newLimiter(),
	}
	payload := strings.Repeat("x", maxIdempotentBody+4096)
	calls := 0
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			a := tenant.Actor{UserID: th.agentID, TenantID: tenantID, Role: "agent", Via: "test"}
			next.ServeHTTP(w, req.WithContext(tenant.WithActor(req.Context(), a)))
		})
	})
	r.Use(srv.idempotency)
	r.Post("/big", func(w http.ResponseWriter, req *http.Request) {
		calls++
		writeJSON(w, http.StatusOK, map[string]any{"blob": payload})
	})

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/big", nil)
		req.Header.Set("Idempotency-Key", "big-body-key-01")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	first := do()
	if first.Code != http.StatusOK {
		t.Fatalf("first: %d %s", first.Code, first.Body.String()[:min(200, first.Body.Len())])
	}
	if first.Body.Len() <= maxIdempotentBody || !strings.Contains(first.Body.String(), payload) {
		t.Fatalf("client body truncated: %d", first.Body.Len())
	}
	second := do()
	if calls != 2 {
		t.Fatalf("oversized response must not be stored for replay, calls=%d", calls)
	}
	if second.Body.Len() <= maxIdempotentBody || !strings.Contains(second.Body.String(), payload) {
		t.Fatalf("retry body truncated: %d", second.Body.Len())
	}
}
