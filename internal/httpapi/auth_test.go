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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/logging"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/reports"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tickets"

	"github.com/jackc/pgx/v5/pgxpool"
)

// authHarness is a running router plus a cookie jar for one test.
type authHarness struct {
	t       *testing.T
	handler http.Handler
	pool    *pgxpool.Pool
	cfg     *config.Config
}

// discardLogger keeps test output quiet without importing the logging package twice.
func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newAuthHarness(t *testing.T) *authHarness {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for auth tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	// Attachments are configured so the upload endpoints are testable; a temp dir keeps
	// the suite off the developer's disk and out of each other's way.
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := logging.New(cfg)

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	metrics := NewMetrics()
	auditSvc := audit.New(cfg, pool, logger)
	ticketSvc := tickets.New(cfg, pool, logger)
	routingSvc := routing.New(cfg, pool, logger)
	slaSvc := sla.New(cfg, pool, logger, nil)
	ticketSvc.SetRouter(routingSvc)
	ticketSvc.SetSLA(slaSvc)
	ticketSvc.WithAudit(auditSvc)
	slaSvc.WithAudit(auditSvc)
	aiSvcD8 := ai.New(cfg, pool, logger)
	kbSvcD8 := kb.New(cfg, pool, logger)
	kbSvcD8.SetAI(aiSvcD8)
	changeSvcD8 := change.New(cfg, pool, logger)
	aiSvcD8.SetTickets(ticketSvc)
	srv := &Server{Cfg: cfg, Pool: pool, Logger: logger, Reg: metrics.Registry, Metrics: metrics,
		Auth: authn.NewService(cfg, pool, logger), Tickets: ticketSvc,
		Routing: routingSvc, Notify: notify.New(cfg, pool, logger), SLA: slaSvc,
		CMDB: cmdb.New(cfg, pool, logger), Change: changeSvcD8,
		AI: aiSvcD8, KB: kbSvcD8, Catalog: catalog.New(cfg, pool, logger, ticketSvc, changeSvcD8),
		Reports: reports.New(cfg, pool, logger), Audit: auditSvc}
	return &authHarness{t: t, handler: NewRouter(srv), pool: pool, cfg: cfg}
}

// makeTenantUser creates an isolated tenant with one user at the given role, returning
// the credentials. Isolation keeps auth tests from fighting over the demo tenant.
func (h *authHarness) makeTenantUser(role string) (tenantSlug, email, password string) {
	h.t.Helper()
	suffix := uuid.NewString()[:8]
	tenantSlug = "t" + suffix
	email = "user-" + suffix + "@example.test"
	password = "Test-Passw0rd-" + suffix

	hash, err := authn.HashPassword(password)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := context.Background()
	var userID string
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, display_name)
		VALUES ($1, $2, 'Test User') RETURNING id`, email, hash).Scan(&userID); err != nil {
		h.t.Fatal(err)
	}
	var tenantID string
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO tenants (slug, name) VALUES ($1, $2) RETURNING id`, tenantSlug, "Tenant "+suffix).Scan(&tenantID); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, $3)`, tenantID, userID, role); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO roles (tenant_id, name, description, is_builtin)
		SELECT $1, r.name, r.description, true
		FROM (VALUES ('admin','admin'),('manager','manager'),('agent','agent'),('requester','requester'),('readonly','readonly')) r(name,description)`,
		tenantID); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	})
	return tenantSlug, email, password
}

// do performs a request against the router and returns the recorder.
func (h *authHarness) do(method, path string, body any, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	return out
}

// login logs in and returns the session cookie plus CSRF token.
func (h *authHarness) login(tenantSlug, email, password string) (*http.Response, map[string]any) {
	h.t.Helper()
	rec := h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": email, "password": password, "tenant": tenantSlug}, nil)
	resp := rec.Result()
	body := decode(h.t, rec)
	return resp, body
}

func assertSameProblem(t *testing.T, a, b *httptest.ResponseRecorder) {
	t.Helper()
	if a.Result().StatusCode != b.Result().StatusCode {
		t.Fatalf("status %d vs %d\n%s\n%s", a.Result().StatusCode, b.Result().StatusCode, a.Body.String(), b.Body.String())
	}
	ab, bb := decode(t, a), decode(t, b)
	for _, key := range []string{"type", "title", "status", "code", "detail"} {
		if fmt.Sprint(ab[key]) != fmt.Sprint(bb[key]) {
			t.Errorf("problem %s: %v vs %v", key, ab[key], bb[key])
		}
	}
}

func sessionCookie(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == authn.SessionCookieName {
			return c
		}
	}
	return nil
}

func TestLoginIssuesSessionAndWhoamiResolves(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("agent")

	resp, body := h.login(slug, email, password)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d body=%v", resp.StatusCode, body)
	}
	cookie := sessionCookie(resp)
	if cookie == nil || cookie.Value == "" {
		t.Fatalf("no session cookie in %v", resp.Cookies())
	}
	if !cookie.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
	csrf, ok := body["csrf_token"].(string)
	if !ok || csrf == "" {
		t.Fatalf("missing csrf_token in %v", body)
	}

	rec := h.do(http.MethodGet, "/api/v1/whoami", nil, nil, cookie)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("whoami status = %d", rec.Result().StatusCode)
	}
	body = decode(t, rec)
	if body["authenticated"] != true {
		t.Errorf("whoami = %v", body)
	}
	if body["email"] != email || body["role"] != "agent" || body["tenant"] != slug {
		t.Errorf("whoami identity mismatch: %v", body)
	}
	var stored string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT s.token_hash FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE u.email::text = $1 AND s.revoked_at IS NULL
		ORDER BY s.created_at DESC LIMIT 1`, email).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	want := authn.HashSessionToken(h.cfg.IsProduction(), h.cfg.SessionSecret, cookie.Value)
	if stored != want {
		t.Fatalf("stored session verifier does not match HashSessionToken")
	}
	if h.cfg.SessionSecret != "" && h.cfg.SessionSecret != config.DevSessionSecret() && stored == authn.HashToken(cookie.Value) {
		t.Fatal("session verifier was not keyed with QUIK_SESSION_SECRET")
	}
	perms, _ := body["permissions"].([]any)
	if len(perms) == 0 {
		t.Error("whoami should report the effective permission set")
	}
}

func TestLoginFailuresAreIndistinguishable(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("agent")

	wrong := h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": email, "password": "not-the-password", "tenant": slug}, nil)
	unknown := h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "ghost-" + uuid.NewString()[:8] + "@example.test", "password": "whatever", "tenant": slug}, nil)

	if wrong.Result().StatusCode != http.StatusUnauthorized || unknown.Result().StatusCode != http.StatusUnauthorized {
		t.Fatalf("statuses: wrong=%d unknown=%d", wrong.Result().StatusCode, unknown.Result().StatusCode)
	}
	if decode(t, wrong)["detail"] != decode(t, unknown)["detail"] {
		t.Error("wrong password and unknown user must return identical detail text")
	}
	_ = password
}

func TestLockoutAfterRepeatedFailures(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, good := h.makeTenantUser("agent")

	var last *httptest.ResponseRecorder
	for i := 0; i < 6; i++ {
		last = h.do(http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": email, "password": "bad-password", "tenant": slug}, nil)
	}
	unknown := h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "ghost-" + uuid.NewString()[:8] + "@example.test", "password": "whatever", "tenant": slug}, nil)
	assertSameProblem(t, last, unknown)

	// The correct password is still refused, and the body matches an unknown account.
	goodResp := h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": email, "password": good, "tenant": slug}, nil)
	assertSameProblem(t, goodResp, unknown)
	var until *time.Time
	if err := h.pool.QueryRow(context.Background(),
		`SELECT locked_until FROM auth_attempts WHERE email = $1`, email).Scan(&until); err != nil {
		t.Fatal(err)
	}
	if until == nil || !until.After(time.Now().Add(-time.Second)) {
		t.Fatalf("server-side lockout was not recorded: %v", until)
	}

	// Unlock for cleanliness.
	if _, err := h.pool.Exec(context.Background(), `DELETE FROM auth_attempts WHERE email = $1`, email); err != nil {
		t.Fatal(err)
	}
}

func TestAnonymousRequestsStayAnonymous(t *testing.T) {
	h := newAuthHarness(t)
	rec := h.do(http.MethodGet, "/api/v1/whoami", nil, nil)
	body := decode(t, rec)
	if body["authenticated"] != false {
		t.Errorf("anonymous whoami = %v", body)
	}
}

func TestGarbageSessionIsRejectedNotIgnored(t *testing.T) {
	h := newAuthHarness(t)
	rec := h.do(http.MethodGet, "/api/v1/whoami", nil, nil,
		&http.Cookie{Name: authn.SessionCookieName, Value: "not-a-real-session"})
	if rec.Result().StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 rather than silently anonymous", rec.Result().StatusCode)
	}
}

func TestCSRFRequiredForCookieWrites(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("agent")
	resp, body := h.login(slug, email, password)
	cookie := sessionCookie(resp)
	if cookie == nil {
		t.Fatal("login did not set a session cookie")
	}
	csrf := body["csrf_token"].(string)

	// Without the CSRF header, a state-changing call is refused.
	bad := h.do(http.MethodPost, "/api/v1/auth/logout", map[string]any{}, nil, cookie)
	if bad.Result().StatusCode != http.StatusForbidden {
		t.Errorf("status without csrf = %d, want 403", bad.Result().StatusCode)
	}
	// With it, logout succeeds.
	good := h.do(http.MethodPost, "/api/v1/auth/logout", map[string]any{},
		map[string]string{authn.CSRFHeaderName: csrf}, cookie)
	if good.Result().StatusCode != http.StatusOK {
		t.Errorf("logout with csrf = %d, want 200: %s", good.Result().StatusCode, good.Body.String())
	}
	// And the session is really gone.
	after := h.do(http.MethodGet, "/api/v1/whoami", nil, nil, cookie)
	if after.Result().StatusCode != http.StatusUnauthorized {
		t.Errorf("after logout whoami = %d, want 401", after.Result().StatusCode)
	}
}

func TestTokenScopesAndPermissions(t *testing.T) {
	h := newAuthHarness(t)

	// Admin logs in once and uses that session+csrf pair throughout.
	adminSlug, adminEmail, adminPass := h.makeTenantUser("admin")
	resp, body := h.login(adminSlug, adminEmail, adminPass)
	adminCookie := sessionCookie(resp)
	csrf := body["csrf_token"].(string)

	mint := h.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "ci-test-" + uuid.NewString()[:8], "scopes": []string{"tickets:read"}},
		map[string]string{authn.CSRFHeaderName: csrf}, adminCookie)
	if mint.Result().StatusCode != http.StatusCreated {
		t.Fatalf("mint token = %d: %s", mint.Result().StatusCode, mint.Body.String())
	}
	token := decode(t, mint)["token"].(string)
	if !strings.HasPrefix(token, authn.TokenPrefix) {
		t.Errorf("token %q does not carry the expected prefix", token)
	}

	// Regression: a token-resolved actor must carry its tenant id. An empty one is
	// invisible at the permission layer but detonates every tenant-scoped query
	// (`tenant_id = ''::uuid`) that the token later runs.
	actor, _, err := authn.NewService(h.cfg, h.pool, discardLogger()).ActorFromToken(context.Background(), token)
	if err != nil {
		t.Fatalf("ActorFromToken: %v", err)
	}
	if actor.TenantID == "" || actor.UserID == "" {
		t.Errorf("token actor is missing ids: %+v", actor)
	}

	// Bearer auth resolves identity and narrows permissions to the scope.
	rec := h.do(http.MethodGet, "/api/v1/whoami", nil, map[string]string{"Authorization": "Bearer " + token})
	bearerBody := decode(t, rec)
	if bearerBody["authenticated"] != true || bearerBody["via"] != "token" {
		t.Fatalf("bearer whoami = %v", bearerBody)
	}
	if bearerBody["email"] != adminEmail {
		t.Errorf("bearer identity = %v, want %s", bearerBody["email"], adminEmail)
	}

	// The scoped token may read tickets… (permission checks run through authz)
	// …but cannot manage tokens, because tickets:read does not imply token:manage.
	list := h.do(http.MethodGet, "/api/v1/tokens", nil, map[string]string{"Authorization": "Bearer " + token})
	if list.Result().StatusCode != http.StatusForbidden {
		t.Errorf("scoped token hit /tokens with %d, want 403", list.Result().StatusCode)
	}

	// The admin session (role admin → "*") can list tokens.
	full := h.do(http.MethodGet, "/api/v1/tokens", nil, nil, adminCookie)
	if full.Result().StatusCode != http.StatusOK {
		t.Errorf("admin list tokens = %d, want 200", full.Result().StatusCode)
	}

	// Revoke it and prove the token stops working immediately.
	id := decode(t, mint)["id"].(string)
	revoke := h.do(http.MethodDelete, "/api/v1/tokens/"+id, nil,
		map[string]string{authn.CSRFHeaderName: csrf}, adminCookie)
	if revoke.Result().StatusCode != http.StatusOK {
		t.Fatalf("revoke = %d: %s", revoke.Result().StatusCode, revoke.Body.String())
	}
	dead := h.do(http.MethodGet, "/api/v1/whoami", nil, map[string]string{"Authorization": "Bearer " + token})
	if dead.Result().StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked token still works: %d", dead.Result().StatusCode)
	}
}

func TestRequesterCannotMintTokens(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("requester")
	resp, body := h.login(slug, email, password)
	cookie := sessionCookie(resp)

	rec := h.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "should-fail"},
		map[string]string{authn.CSRFHeaderName: body["csrf_token"].(string)}, cookie)
	if rec.Result().StatusCode != http.StatusForbidden {
		t.Errorf("requester minted a token: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
}

func TestInviteAcceptFlowSetsRoleAndPassword(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("admin")
	resp, body := h.login(slug, email, password)
	cookie := sessionCookie(resp)
	csrf := body["csrf_token"].(string)

	invitee := "newcomer-" + uuid.NewString()[:8] + "@example.test"
	inv := h.do(http.MethodPost, "/api/v1/auth/invite", map[string]any{"email": invitee, "role": "agent"},
		map[string]string{authn.CSRFHeaderName: csrf}, cookie)
	if inv.Result().StatusCode != http.StatusCreated {
		t.Fatalf("invite = %d: %s", inv.Result().StatusCode, inv.Body.String())
	}
	token := decode(t, inv)["token"].(string)

	newPass := "Brand-New-Passw0rd"
	acc := h.do(http.MethodPost, "/api/v1/auth/invite/accept", map[string]any{"token": token, "password": newPass}, nil)
	if acc.Result().StatusCode != http.StatusOK {
		t.Fatalf("accept = %d: %s", acc.Result().StatusCode, acc.Body.String())
	}
	accBody := decode(t, acc)
	if accBody["role"] != "agent" {
		t.Errorf("invited user role = %v, want agent", accBody["role"])
	}
	if sessionCookie(acc.Result()) == nil {
		t.Error("accepting an invite should sign the user in")
	}

	// The invite cannot be replayed.
	again := h.do(http.MethodPost, "/api/v1/auth/invite/accept", map[string]any{"token": token, "password": newPass}, nil)
	if again.Result().StatusCode != http.StatusUnauthorized {
		t.Errorf("invite replay accepted: %d", again.Result().StatusCode)
	}
}

func TestLoginAuditTrail(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("agent")

	h.login(slug, email, password)
	h.do(http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": email, "password": "wrong", "tenant": slug}, nil)

	// Give the audit writes a moment, then read them back.
	deadline := time.Now().Add(2 * time.Second)
	var count int
	for time.Now().Before(deadline) {
		if err := h.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM auth_audit WHERE email = $1`, email).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if count < 2 {
		t.Fatalf("expected at least 2 auth_audit rows for %s, got %d", email, count)
	}
}

// Day 11: concurrent-session cap. With the cap at 2, the third login must
// revoke the oldest session — stale cookies on shared machines die quietly,
// while the two newest keep working.
func TestSessionCapEvictsOldest(t *testing.T) {
	t.Setenv("QUIK_AUTH_MAX_SESSIONS", "2")
	h := newAuthHarness(t)
	slug, email, pw := h.makeTenantUser("agent")

	var cookies []*http.Cookie
	for i := 0; i < 3; i++ {
		resp, _ := h.login(slug, email, pw)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login %d: %d", i, resp.StatusCode)
		}
		cookies = append(cookies, sessionCookie(resp))
	}
	whoami := func(c *http.Cookie) int {
		rec := h.do(http.MethodGet, "/api/v1/whoami", nil, nil, c)
		return rec.Result().StatusCode
	}
	if got := whoami(cookies[0]); got != http.StatusUnauthorized {
		t.Errorf("oldest session: got %d, want 401 (evicted)", got)
	}
	for _, i := range []int{1, 2} {
		if got := whoami(cookies[i]); got != http.StatusOK {
			t.Errorf("session %d: got %d, want 200", i, got)
		}
	}
}

// When the identity store cannot answer at all (pool exhausted, DB blip), a
// caller with a cookie must be told "unavailable", not lied to with a 401
// "sign in again" — a pool-starved deployment once answered 12k+ fake-401s.
func TestAuthenticateStoreDownIsUnavailable(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Skip("config.Load needs the test env:", err)
	}
	cfg.LogLevel = "error"
	logger := discardLogger()
	ctx := context.Background()
	dead, err := pgxpool.New(ctx, "postgres://nobody@127.0.0.1:1/nodb?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()

	metrics := NewMetrics()
	srv := &Server{Cfg: cfg, Pool: dead, Logger: logger, Reg: metrics.Registry,
		Metrics: metrics, Auth: authn.NewService(cfg, dead, logger)}
	router := NewRouter(srv)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.AddCookie(&http.Cookie{Name: authn.SessionCookieName, Value: "irrelevant-store-is-down"})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store down behind a cookie: got %d, want 503 (body %s)", rec.Code, rec.Body.String())
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Error("503 must carry Retry-After so honest clients back off, not retry-storm")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["code"] != "auth_unavailable" {
		t.Errorf("body = %s", rec.Body.String())
	}

	// A caller with NO credential stays a plain 401 on a protected route
	// (nothing was broken for them). /whoami is deliberately public by design.
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/notifications", nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Errorf("anonymous on protected route must be 401, got %d", rec2.Code)
	}
}

func (h *authHarness) passwordHash(email string) string {
	h.t.Helper()
	var hash string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT password_hash FROM users WHERE email = $1`, email).Scan(&hash); err != nil {
		h.t.Fatal(err)
	}
	return hash
}

func (h *authHarness) inviteConsumed(token string) bool {
	h.t.Helper()
	var accepted *time.Time
	if err := h.pool.QueryRow(context.Background(),
		`SELECT accepted_at FROM invites WHERE token_hash = $1`, authn.HashToken(token)).Scan(&accepted); err != nil {
		h.t.Fatal(err)
	}
	return accepted != nil
}

func TestManagerCannotInviteAdmin(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("manager")
	resp, body := h.login(slug, email, password)
	cookie := sessionCookie(resp)
	csrf := body["csrf_token"].(string)
	hdr := map[string]string{authn.CSRFHeaderName: csrf}

	target := "escalation-" + uuid.NewString()[:8] + "@example.test"
	inv := h.do(http.MethodPost, "/api/v1/auth/invite", map[string]any{"email": target, "role": "admin"}, hdr, cookie)
	if inv.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("manager invite admin: status %d", inv.Result().StatusCode)
	}
	if decode(t, inv)["code"] != "role_not_grantable" {
		t.Fatalf("manager invite admin code = %v", decode(t, inv)["code"])
	}
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM invites WHERE email = $1`, target).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("rejected admin invite was stored")
	}

	agentEmail := "agent-" + uuid.NewString()[:8] + "@example.test"
	ok := h.do(http.MethodPost, "/api/v1/auth/invite", map[string]any{"email": agentEmail, "role": "agent"}, hdr, cookie)
	if ok.Result().StatusCode != http.StatusCreated {
		t.Fatalf("manager invite agent: status %d", ok.Result().StatusCode)
	}
}

func TestAcceptInviteExistingUserKeepsPassword(t *testing.T) {
	h := newAuthHarness(t)
	victimSlug, victimEmail, victimPass := h.makeTenantUser("requester")
	before := h.passwordHash(victimEmail)

	adminSlug, adminEmail, adminPass := h.makeTenantUser("admin")
	adminResp, adminBody := h.login(adminSlug, adminEmail, adminPass)
	adminCookie := sessionCookie(adminResp)
	csrf := adminBody["csrf_token"].(string)

	inv := h.do(http.MethodPost, "/api/v1/auth/invite",
		map[string]any{"email": victimEmail, "role": "agent"},
		map[string]string{authn.CSRFHeaderName: csrf}, adminCookie)
	if inv.Result().StatusCode != http.StatusCreated {
		t.Fatalf("invite status %d", inv.Result().StatusCode)
	}
	token, _ := decode(t, inv)["token"].(string)
	if token == "" {
		t.Fatal("invite response missing token")
	}
	takeover := map[string]any{"token": token, "password": "Takeover-Password-1"}

	anon := h.do(http.MethodPost, "/api/v1/auth/invite/accept", takeover, nil)
	if anon.Result().StatusCode != http.StatusConflict || decode(t, anon)["code"] != "invite_signin_required" {
		t.Fatalf("anonymous accept: status %d code %v", anon.Result().StatusCode, decode(t, anon)["code"])
	}
	if h.passwordHash(victimEmail) != before {
		t.Fatal("anonymous accept changed password_hash")
	}
	if h.inviteConsumed(token) {
		t.Fatal("anonymous accept consumed the invite")
	}

	wrong := h.do(http.MethodPost, "/api/v1/auth/invite/accept", takeover, nil, adminCookie)
	if wrong.Result().StatusCode != http.StatusForbidden || decode(t, wrong)["code"] != "invite_wrong_user" {
		t.Fatalf("wrong user accept: status %d code %v", wrong.Result().StatusCode, decode(t, wrong)["code"])
	}
	if h.passwordHash(victimEmail) != before {
		t.Fatal("wrong-user accept changed password_hash")
	}
	if h.inviteConsumed(token) {
		t.Fatal("wrong-user accept consumed the invite")
	}

	vresp, _ := h.login(victimSlug, victimEmail, victimPass)
	vcookie := sessionCookie(vresp)
	acc := h.do(http.MethodPost, "/api/v1/auth/invite/accept", takeover, nil, vcookie)
	if acc.Result().StatusCode != http.StatusOK {
		t.Fatalf("matching accept: status %d", acc.Result().StatusCode)
	}
	if decode(t, acc)["role"] != "agent" {
		t.Fatalf("joined role = %v", decode(t, acc)["role"])
	}
	if h.passwordHash(victimEmail) != before {
		t.Fatal("matching accept changed password_hash")
	}
	if !h.inviteConsumed(token) {
		t.Fatal("matching accept left the invite pending")
	}

	// Original password still signs in, including to the new tenant.
	again, againBody := h.login(adminSlug, victimEmail, victimPass)
	if again.StatusCode != http.StatusOK {
		t.Fatalf("login with original password: %d", again.StatusCode)
	}
	if againBody["role"] != "agent" {
		t.Fatalf("login role = %v", againBody["role"])
	}
	home, homeBody := h.login(victimSlug, victimEmail, victimPass)
	if home.StatusCode != http.StatusOK || homeBody["role"] != "requester" {
		t.Fatalf("original membership: status %d role %v", home.StatusCode, homeBody["role"])
	}
}

func TestAcceptInviteAlreadyMemberUnchanged(t *testing.T) {
	h := newAuthHarness(t)
	slug, email, password := h.makeTenantUser("admin")
	before := h.passwordHash(email)
	resp, body := h.login(slug, email, password)
	cookie := sessionCookie(resp)
	csrf := body["csrf_token"].(string)

	inv := h.do(http.MethodPost, "/api/v1/auth/invite",
		map[string]any{"email": email, "role": "agent"},
		map[string]string{authn.CSRFHeaderName: csrf}, cookie)
	if inv.Result().StatusCode != http.StatusCreated {
		t.Fatalf("invite status %d", inv.Result().StatusCode)
	}
	token, _ := decode(t, inv)["token"].(string)
	if token == "" {
		t.Fatal("invite response missing token")
	}
	bodyIn := map[string]any{"token": token, "password": "Takeover-Password-1"}

	anon := h.do(http.MethodPost, "/api/v1/auth/invite/accept", bodyIn, nil)
	if anon.Result().StatusCode != http.StatusConflict || decode(t, anon)["code"] != "invite_signin_required" {
		t.Fatalf("anonymous accept: status %d code %v", anon.Result().StatusCode, decode(t, anon)["code"])
	}
	if h.inviteConsumed(token) {
		t.Fatal("anonymous accept consumed the invite")
	}

	acc := h.do(http.MethodPost, "/api/v1/auth/invite/accept", bodyIn, nil, cookie)
	if acc.Result().StatusCode != http.StatusConflict || decode(t, acc)["code"] != "already_member" {
		t.Fatalf("member accept: status %d code %v", acc.Result().StatusCode, decode(t, acc)["code"])
	}
	if h.passwordHash(email) != before {
		t.Fatal("already-member accept changed password_hash")
	}
	if h.inviteConsumed(token) {
		t.Fatal("already-member accept consumed the invite")
	}
	var role string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT m.role FROM memberships m
		JOIN users u ON u.id = m.user_id
		JOIN tenants t ON t.id = m.tenant_id
		WHERE t.slug = $1 AND u.email = $2`, slug, email).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "admin" {
		t.Fatalf("role changed to %s", role)
	}
}
