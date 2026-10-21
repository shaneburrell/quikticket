package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// ticketHarness is a tenant with an agent and a requester, the shipped workflow, and a
// signed-in session for each. It reuses the auth harness so the auth path under test is
// the real one, not a shortcut.
type ticketHarness struct {
	h                    *authHarness
	tenant               string
	agentEmail, agentPW  string
	reqEmail, reqPW      string
	agentID, requesterID string
}

func newTicketHarness(t *testing.T) *ticketHarness {
	t.Helper()
	h := newAuthHarness(t)

	suffix := uuid.NewString()[:8]
	slug := "tk" + suffix
	ctx := context.Background()

	var tenantID string
	if err := h.pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1,$2,'INC') RETURNING id`,
		slug, "Ticket Tenant "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO roles (tenant_id, name, description, is_builtin)
		SELECT $1, r.name, r.description, true
		FROM (VALUES ('admin','admin'),('manager','manager'),('agent','agent'),('requester','requester'),('readonly','readonly')) r(name,description)`,
		tenantID); err != nil {
		t.Fatal(err)
	}
	if err := repo.NewTickets(h.pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	th := &ticketHarness{h: h, tenant: slug}
	th.agentEmail, th.agentPW, th.agentID = mkUser(t, h, tenantID, "agent")
	th.reqEmail, th.reqPW, th.requesterID = mkUser(t, h, tenantID, "requester")
	return th
}

func mkUser(t *testing.T, h *authHarness, tenantID, role string) (email, password, id string) {
	t.Helper()
	suffix := uuid.NewString()[:8]
	email = role + "-" + suffix + "@example.test"
	password = "Test-Passw0rd-" + suffix
	hash, err := authn.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := h.pool.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, display_name) VALUES ($1,$2,$3) RETURNING id`,
		email, hash, role+" "+suffix).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return email, password, id
}

// session logs in and returns the cookie + CSRF header pair every later call needs.
func (th *ticketHarness) session(t *testing.T, email, password string) (map[string]string, []*http.Cookie) {
	t.Helper()
	resp, body := th.h.login(th.tenant, email, password)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: %d", resp.StatusCode)
	}
	csrf, _ := body["csrf_token"].(string)
	if csrf == "" {
		t.Fatal("no csrf token in login response")
	}
	return map[string]string{authn.CSRFHeaderName: csrf}, []*http.Cookie{sessionCookie(resp)}
}

func (th *ticketHarness) create(t *testing.T, headers map[string]string, cookies []*http.Cookie, body map[string]any) map[string]any {
	t.Helper()
	rec := th.h.do(http.MethodPost, "/api/v1/tickets", body, headers, cookies...)
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("create ticket: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	return decode(t, rec)
}

func TestTicketRESTLifecycle(t *testing.T) {
	th := newTicketHarness(t)
	headers, cookies := th.session(t, th.agentEmail, th.agentPW)

	// Schema is what a client reads before it can act.
	rec := th.h.do(http.MethodGet, "/api/v1/ticket-schema", nil, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("schema: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var schema struct {
		Types []struct {
			Name     string `json:"name"`
			Statuses []struct {
				Name string `json:"name"`
			} `json:"statuses"`
		} `json:"types"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Types) != 3 {
		t.Errorf("expected 3 types, got %d", len(schema.Types))
	}

	// Create: priority comes from the matrix, the number from the type's prefix.
	tkt := th.create(t, headers, cookies, map[string]any{
		"type": "incident", "title": "VPN keeps dropping on the second floor",
		"impact": "high", "urgency": "critical", "tags": []string{"vpn"},
		"custom_fields": map[string]any{"site": "emea"},
		"comment":       "Reported by three users in one hour.",
	})
	if !strings.HasPrefix(tkt["number"].(string), "INC-") {
		t.Errorf("number = %v, want INC-…", tkt["number"])
	}
	if tkt["priority"] != "critical" {
		t.Errorf("priority = %v, want critical (high impact x critical urgency)", tkt["priority"])
	}
	id := tkt["id"].(string)

	// Reading it back bundles the conversation and the allowed moves.
	rec = th.h.do(http.MethodGet, "/api/v1/tickets/"+id, nil, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if comments, _ := detail["comments"].([]any); len(comments) != 1 {
		t.Errorf("the opening comment should be there, got %v", detail["comments"])
	}

	// Search by full text and by filter.
	rec = th.h.do(http.MethodGet, "/api/v1/tickets?q=dropping&open=true", nil, headers, cookies...)
	items := decode(t, rec)["items"].([]any)
	if len(items) != 1 {
		t.Errorf("text search returned %d items, want 1", len(items))
	}
	rec = th.h.do(http.MethodGet, "/api/v1/tickets?tag=vpn&sort=number&dir=asc", nil, headers, cookies...)
	if items := decode(t, rec)["items"].([]any); len(items) != 1 {
		t.Errorf("tag filter returned %d, want 1", len(items))
	}
	rec = th.h.do(http.MethodGet, "/api/v1/tickets?priority=low", nil, headers, cookies...)
	if items := decode(t, rec)["items"].([]any); len(items) != 0 {
		t.Errorf("priority filter leaked %d tickets", len(items))
	}

	// Bad filters are 400, not 500.
	if rec := th.h.do(http.MethodGet, "/api/v1/tickets?priority=urgent", nil, headers, cookies...); rec.Result().StatusCode != http.StatusBadRequest {
		t.Errorf("bad filter = %d, want 400", rec.Result().StatusCode)
	}

	// Workflow: skipping a state is refused with an explanation.
	rec = th.h.do(http.MethodPost, "/api/v1/tickets/"+id+"/transition",
		map[string]any{"to": "resolved"}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("illegal move = %d %s, want 422", rec.Result().StatusCode, rec.Body.String())
	}
	if code := decode(t, rec)["code"]; code != "transition_not_allowed" {
		t.Errorf("problem code = %v", code)
	}

	rec = th.h.do(http.MethodPost, "/api/v1/tickets/"+id+"/transition",
		map[string]any{"to": "in_progress"}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("start work: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// Resolve needs guards; the API says exactly which.
	rec = th.h.do(http.MethodGet, "/api/v1/tickets/"+id+"/transitions", nil, headers, cookies...)
	var moves struct {
		Transitions []struct {
			To      string   `json:"to"`
			Allowed bool     `json:"allowed"`
			Missing []string `json:"missing_fields"`
		} `json:"transitions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &moves); err != nil {
		t.Fatal(err)
	}
	var resolve *struct {
		To      string   `json:"to"`
		Allowed bool     `json:"allowed"`
		Missing []string `json:"missing_fields"`
	}
	for i := range moves.Transitions {
		if moves.Transitions[i].To == "resolved" {
			resolve = &moves.Transitions[i]
		}
	}
	if resolve == nil || resolve.Allowed || len(resolve.Missing) == 0 {
		t.Errorf("resolve should be blocked with reasons: %+v", resolve)
	}

	rec = th.h.do(http.MethodPost, "/api/v1/tickets/"+id+"/transition", map[string]any{
		"to": "resolved", "comment": "Restarted the VPN adapter",
		"fields": map[string]any{"assignee_id": th.agentID, "custom": map[string]any{"resolution_code": "fully_resolved"}},
	}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("guarded transition: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if got := decode(t, rec)["ticket"].(map[string]any)["status"]; got != "resolved" {
		t.Errorf("status = %v, want resolved", got)
	}

	// Patch with an optimistic lock, then trip it.
	prio := "low"
	rec = th.h.do(http.MethodPatch, "/api/v1/tickets/"+id, map[string]any{"priority": prio}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if etag := rec.Result().Header.Get("ETag"); etag == "" {
		t.Error("a patch response should carry an ETag")
	}
	rec = th.h.do(http.MethodPatch, "/api/v1/tickets/"+id,
		map[string]any{"priority": "high", "expected_version": 1}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusConflict {
		t.Errorf("stale write = %d, want 409", rec.Result().StatusCode)
	}

	// Timeline and comments.
	rec = th.h.do(http.MethodGet, "/api/v1/tickets/"+id+"/activities", nil, headers, cookies...)
	acts := decode(t, rec)["activities"].([]any)
	if len(acts) < 3 {
		t.Errorf("timeline should record create/comment/transition, got %d rows", len(acts))
	}

	// Queue.
	rec = th.h.do(http.MethodGet, "/api/v1/tickets/queue", nil, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("queue: %d", rec.Result().StatusCode)
	}
}

func TestTicketRESTRequesterVisibility(t *testing.T) {
	th := newTicketHarness(t)
	agentHeaders, agentCookies := th.session(t, th.agentEmail, th.agentPW)
	reqHeaders, reqCookies := th.session(t, th.reqEmail, th.reqPW)

	other := th.create(t, agentHeaders, agentCookies, map[string]any{
		"type": "incident", "title": "another user's ticket",
	})

	// A requester asking for someone else's ticket gets the same answer as a typo.
	if rec := th.h.do(http.MethodGet, "/api/v1/tickets/"+other["id"].(string), nil, reqHeaders, reqCookies...); rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("foreign ticket = %d, want 404", rec.Result().StatusCode)
	}
	rec := th.h.do(http.MethodGet, "/api/v1/tickets", nil, reqHeaders, reqCookies...)
	if items := decode(t, rec)["items"]; items != nil {
		if list, ok := items.([]any); ok && len(list) > 0 {
			t.Errorf("requester search leaked %d tickets", len(list))
		}
	}

	mine := th.create(t, reqHeaders, reqCookies, map[string]any{
		"type": "incident", "title": "my printer is on fire",
	})
	if rec := th.h.do(http.MethodGet, "/api/v1/tickets/"+mine["id"].(string), nil, reqHeaders, reqCookies...); rec.Result().StatusCode != http.StatusOK {
		t.Errorf("own ticket = %d, want 200", rec.Result().StatusCode)
	}

	// Requesters may not assign or transition.
	rec = th.h.do(http.MethodPatch, "/api/v1/tickets/"+mine["id"].(string),
		map[string]any{"assignee_id": th.agentID}, reqHeaders, reqCookies...)
	if rec.Result().StatusCode != http.StatusForbidden {
		t.Errorf("requester assigning = %d, want 403", rec.Result().StatusCode)
	}
	rec = th.h.do(http.MethodPost, "/api/v1/tickets/"+mine["id"].(string)+"/transition",
		map[string]any{"to": "in_progress"}, reqHeaders, reqCookies...)
	if rec.Result().StatusCode != http.StatusForbidden {
		t.Errorf("requester transition = %d, want 403", rec.Result().StatusCode)
	}
}

func TestTicketRESTBulkReportsPerRow(t *testing.T) {
	th := newTicketHarness(t)
	headers, cookies := th.session(t, th.agentEmail, th.agentPW)

	first := th.create(t, headers, cookies, map[string]any{"type": "incident", "title": "bulk one"})
	second := th.create(t, headers, cookies, map[string]any{"type": "incident", "title": "bulk two"})

	rec := th.h.do(http.MethodPost, "/api/v1/tickets/bulk", map[string]any{
		"ids": []string{
			first["id"].(string), second["id"].(string), uuid.NewString(),
		},
		"assignee_id": th.agentID,
	}, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("bulk: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var res struct {
		Requested int `json:"requested"`
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Requested != 3 || res.Succeeded != 2 || res.Failed != 1 {
		t.Errorf("bulk result = %+v, want 3/2/1", res)
	}
}

func TestTicketRESTAttachments(t *testing.T) {
	th := newTicketHarness(t)
	headers, cookies := th.session(t, th.agentEmail, th.agentPW)
	tkt := th.create(t, headers, cookies, map[string]any{"type": "incident", "title": "needs a log file"})
	id := tkt["id"].(string)

	// Raw-body upload: what a script or an agent sends.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tickets/"+id+"/attachments?filename=syslog.txt",
		strings.NewReader("kernel: vpn0: link down\n"))
	req.Header.Set("Content-Type", "text/plain")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	th.h.handler.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var att map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &att); err != nil {
		t.Fatal(err)
	}
	if att["file_name"] != "syslog.txt" {
		t.Errorf("name = %v", att["file_name"])
	}

	rec = th.h.do(http.MethodGet, "/api/v1/attachments/"+att["id"].(string), nil, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("download = %d", rec.Result().StatusCode)
	}
	if body := rec.Body.String(); !strings.Contains(body, "vpn0") {
		t.Errorf("downloaded %q", body)
	}
	if ct := rec.Result().Header.Get("Content-Type"); ct != "text/plain" {
		t.Errorf("content type = %q", ct)
	}

	rec = th.h.do(http.MethodGet, "/api/v1/tickets/"+id+"/attachments", nil, headers, cookies...)
	if list := decode(t, rec)["attachments"].([]any); len(list) != 1 {
		t.Errorf("list = %d attachments, want 1", len(list))
	}
}
