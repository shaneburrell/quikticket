package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/notify"
)

// routingHarness: one tenant with an admin, an agent, and a requester, plus the
// routing and notify services wired into the router (done in newAuthHarness).
type routingHarness struct {
	th                         *ticketHarness
	adminEmail, adminPW, admin string
	agentID                    string
}

func newRoutingHarness(t *testing.T) *routingHarness {
	t.Helper()
	th := newTicketHarness(t)
	ctx := context.Background()
	var tenantID string
	if err := th.h.pool.QueryRow(ctx, `SELECT id FROM tenants WHERE slug = $1`, th.tenant).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	email, pw, id := mkUser(t, th.h, tenantID, "admin")
	return &routingHarness{th: th, adminEmail: email, adminPW: pw, admin: id, agentID: th.agentID}
}

func (r *routingHarness) doAs(t *testing.T, role, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var email, pw string
	switch role {
	case "admin":
		email, pw = r.adminEmail, r.adminPW
	case "agent":
		email, pw = r.th.agentEmail, r.th.agentPW
	case "requester":
		email, pw = r.th.reqEmail, r.th.reqPW
	}
	headers, cookies := r.th.session(t, email, pw)
	return r.th.h.do(method, path, body, headers, cookies...)
}

func TestRoutingRESTCRUDAndAuthz(t *testing.T) {
	r := newRoutingHarness(t)

	rec := r.doAs(t, "admin", "POST", "/api/v1/groups", map[string]any{
		"name":     "Service Desk",
		"strategy": "round_robin",
		"members":  []map[string]string{{"user_id": r.agentID}},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("create group: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	g := decode(t, rec)
	if g["name"] != "Service Desk" {
		t.Fatalf("group body: %v", g)
	}

	rec = r.doAs(t, "admin", "PUT", "/api/v1/queues/frontline", map[string]any{"group": "Service Desk"})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("create queue: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	q := decode(t, rec)
	if q["name"] != "frontline" || q["group_name"] != "Service Desk" {
		t.Fatalf("queue body: %v", q)
	}

	rec = r.doAs(t, "admin", "PUT", "/api/v1/routing-rules/network-first", map[string]any{
		"sort":       10,
		"conditions": []map[string]any{{"field": "category", "op": "eq", "value": "network"}},
		"actions":    map[string]any{"queue": "frontline", "group": "Service Desk", "assign": "round_robin"},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("create rule: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// Reads are staff-capable: agent yes, requester no.
	if rec = r.doAs(t, "agent", "GET", "/api/v1/routing-rules", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("agent list rules: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "requester", "GET", "/api/v1/groups", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester list groups must be 403, got %d", rec.Result().StatusCode)
	}
	// Writes are manager-capable: agent gets a clean 403.
	if rec = r.doAs(t, "agent", "POST", "/api/v1/queues", map[string]any{"name": "nope"}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent create queue must be 403, got %d", rec.Result().StatusCode)
	}
	// A rule with a bad action is rejected with 400, not stored.
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/routing-rules/broken", map[string]any{
		"actions": map[string]any{"assign": "horoscope"},
	}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("bad rule must be 400, got %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// workload view includes members
	rec = r.doAs(t, "admin", "GET", "/api/v1/groups/workload", nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	var wl struct {
		Groups []struct {
			Name    string           `json:"name"`
			Members []map[string]any `json:"members"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wl); err != nil {
		t.Fatal(err)
	}
	if len(wl.Groups) != 1 || len(wl.Groups[0].Members) != 1 {
		t.Fatalf("workload: %s", rec.Body.String())
	}
}

func TestRoutingAppliesOnCreateREST(t *testing.T) {
	r := newRoutingHarness(t)
	r.doAs(t, "admin", "POST", "/api/v1/groups", map[string]any{
		"name": "NetOps", "members": []map[string]string{{"user_id": r.agentID}},
	})
	r.doAs(t, "admin", "PUT", "/api/v1/queues/net-q", map[string]any{"group": "NetOps"})
	rec := r.doAs(t, "admin", "PUT", "/api/v1/routing-rules/net", map[string]any{
		"conditions": []map[string]any{{"field": "category", "op": "eq", "value": "network"}},
		"actions":    map[string]any{"queue": "net-q", "group": "NetOps", "assign": "round_robin"},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	}

	headers, cookies := r.th.session(t, r.th.agentEmail, r.th.agentPW)
	tkt := r.th.create(t, headers, cookies, map[string]any{
		"type": "incident", "title": "VPN tunnel keeps dropping",
		"requester_id": r.th.requesterID, "category": "network",
	})
	if tkt["queue_name"] != "net-q" || tkt["group_name"] != "NetOps" {
		t.Fatalf("created ticket not routed: %v", tkt)
	}
	if tkt["assignee_id"] != r.agentID {
		t.Fatalf("round robin must assign the only member: %v", tkt["assignee_id"])
	}

	// queue filter through the standard list endpoint
	rec = r.th.h.do("GET", "/api/v1/tickets?queue=net-q", nil, headers, cookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0]["id"] != tkt["id"] {
		t.Fatalf("queue filter: %s", rec.Body.String())
	}
}

func TestInboxAndPrefsREST(t *testing.T) {
	r := newRoutingHarness(t)
	pool := r.th.h.pool
	cfg := r.th.h.cfg
	consumer := notify.NewConsumer(cfg, pool, discardLogger())
	drain := func() {
		ctx := context.Background()
		if err := consumer.ConsumeOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := consumer.DeliverOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// agent opens a ticket for the requester → requester should hear about it
	headers, cookies := r.th.session(t, r.th.agentEmail, r.th.agentPW)
	tkt := r.th.create(t, headers, cookies, map[string]any{
		"type": "incident", "title": "Shared drive full", "requester_id": r.th.requesterID,
	})
	_ = tkt
	drain()

	rec := r.doAs(t, "requester", "GET", "/api/v1/notifications", nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("inbox: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var inbox struct {
		Items  []map[string]any `json:"items"`
		Unread int              `json:"unread"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &inbox); err != nil {
		t.Fatal(err)
	}
	if len(inbox.Items) != 1 || inbox.Unread != 1 {
		t.Fatalf("inbox: %s", rec.Body.String())
	}
	id := inbox.Items[0]["id"].(string)

	rec = r.doAs(t, "requester", "POST", "/api/v1/notifications/"+id+"/read", nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("mark read: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	rec = r.doAs(t, "requester", "GET", "/api/v1/notifications", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &inbox); err != nil {
		t.Fatal(err)
	}
	if inbox.Unread != 0 {
		t.Fatalf("badge should be clear: %s", rec.Body.String())
	}

	// prefs round-trip + validation
	rec = r.doAs(t, "requester", "PUT", "/api/v1/notifications/prefs", map[string]any{
		"channels":    map[string]bool{"in_app": true, "email": false},
		"digest":      "daily",
		"quiet_hours": map[string]string{"start": "22:00", "end": "07:00", "tz": "UTC"},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("set prefs: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	rec = r.doAs(t, "requester", "GET", "/api/v1/notifications/prefs", nil)
	var prefs map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &prefs); err != nil {
		t.Fatal(err)
	}
	if prefs["digest"] != "daily" {
		t.Fatalf("prefs: %s", rec.Body.String())
	}
	if rec = r.doAs(t, "requester", "PUT", "/api/v1/notifications/prefs", map[string]any{"digest": "vibes"}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("bad digest must 400, got %d", rec.Result().StatusCode)
	}
}

func TestWebhooksREST(t *testing.T) {
	r := newRoutingHarness(t)

	rec := r.doAs(t, "admin", "PUT", "/api/v1/webhooks/pager", map[string]any{
		"url": "https://example.invalid/hook", "secret": "shhh", "events": []string{"ticket.created"},
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("upsert webhook: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	rec = r.doAs(t, "admin", "GET", "/api/v1/webhooks", nil)
	var out struct {
		Webhooks []map[string]any `json:"webhooks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Webhooks) != 1 || out.Webhooks[0]["name"] != "pager" {
		t.Fatalf("list: %s", rec.Body.String())
	}
	if _, leaked := out.Webhooks[0]["secret"]; leaked {
		t.Fatal("secret must never be echoed back")
	}
	// non-https would be caught here too; bad scheme fails cleanly
	if rec = r.doAs(t, "admin", "PUT", "/api/v1/webhooks/bad", map[string]any{"url": "ftp://nope"}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("bad url must 400, got %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "requester", "GET", "/api/v1/webhooks", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester webhooks read must 403, got %d", rec.Result().StatusCode)
	}
	// RoutingRead (agent) is not enough: the list route requires routing:manage,
	// the same gate as create, update, and delete.
	if rec = r.doAs(t, "agent", "GET", "/api/v1/webhooks", nil); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent webhooks list must 403, got %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var denied map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &denied); err != nil {
		t.Fatal(err)
	}
	if denied["code"] != "permission_denied" {
		t.Fatalf("webhook list denial code = %v", denied["code"])
	}
}

// TestSSEStreamLive proves the acceptance clock: a notification created after the
// stream opened must arrive well under a second, without polling.
func TestSSEStreamLive(t *testing.T) {
	r := newRoutingHarness(t)
	h := r.th.h
	cfg := h.cfg
	consumer := notify.NewConsumer(cfg, h.pool, discardLogger())

	ts := httptest.NewServer(h.handler)
	defer ts.Close()

	headers, cookies := r.th.session(t, r.th.reqEmail, r.th.reqPW)
	_ = headers

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type: %q", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	readEvent := func(want string) string {
		// read SSE frames until one with the wanted event name arrives
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: "+want) {
				data := ""
				for scanner.Scan() {
					d := scanner.Text()
					if d == "" {
						break
					}
					data += strings.TrimPrefix(d, "data: ")
				}
				return data
			}
		}
		return ""
	}
	ready := readEvent("ready")
	if !strings.Contains(ready, "unread") {
		t.Fatalf("ready frame: %q", ready)
	}

	// Now make something happen: agent opens a ticket for the requester, worker drains.
	agentHeaders, agentCookies := r.th.session(t, r.th.agentEmail, r.th.agentPW)
	tkt := r.th.create(t, agentHeaders, agentCookies, map[string]any{
		"type": "incident", "title": "Printer jammed", "requester_id": r.th.requesterID,
	})
	start := time.Now()
	if err := consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}

	data := readEvent("notification")
	if data == "" {
		t.Fatal("no notification frame arrived")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("notification took %v, acceptance is <1s", elapsed)
	}
	var frame struct {
		Unread int `json:"unread"`
		Item   struct {
			Title string `json:"title"`
		} `json:"item"`
	}
	if err := json.Unmarshal([]byte(data), &frame); err != nil {
		t.Fatalf("frame: %s", data)
	}
	if frame.Unread < 1 || !strings.Contains(frame.Item.Title, "Printer jammed") {
		t.Fatalf("frame body: %+v", frame)
	}

	entityData := readEvent("entity_updated")
	var entity struct {
		Type string `json:"entity_type"`
		Ref  string `json:"entity_ref"`
	}
	if err := json.Unmarshal([]byte(entityData), &entity); err != nil {
		t.Fatalf("entity_updated frame: %q: %v", entityData, err)
	}
	if entity.Type != "ticket" || entity.Ref != tkt["number"] {
		t.Fatalf("entity_updated frame: %+v, ticket: %v", entity, tkt)
	}
}
