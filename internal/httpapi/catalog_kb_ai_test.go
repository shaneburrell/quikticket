package httpapi

import (
	"context"
	"net/http"
	"testing"
)

// The Day-8 REST surface: catalog browse → order → manager approval →
// fulfillment, the KB review workflow with publish permissions enforced, and
// the keyword-only AI assist endpoints.
func TestCatalogKBRest(t *testing.T) {
	r := newRoutingHarness(t)
	th := r.th
	ctx := context.Background()
	var tenantID string
	if err := th.h.pool.QueryRow(ctx, `SELECT id FROM tenants WHERE slug = $1`, th.tenant).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	mgrEmail, mgrPW, _ := mkUser(t, th.h, tenantID, "manager")
	mgrHeaders, mgrCookies := th.session(t, mgrEmail, mgrPW)

	// --- catalog -------------------------------------------------------------

	if rec := r.doAs(t, "admin", "PUT", "/api/v1/catalog/categories/IT", map[string]any{"sort_order": 1}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("category: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	formSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"model":  map[string]any{"type": "string", "enum": []string{"T14", "XPS"}},
			"reason": map[string]any{"type": "string"},
		},
		"required": []string{"model", "reason"},
	}
	if rec := r.doAs(t, "agent", "PUT", "/api/v1/catalog/items/New%20Laptop", map[string]any{}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent may not author catalog: %d", rec.Result().StatusCode)
	}
	if rec := r.doAs(t, "admin", "PUT", "/api/v1/catalog/items/New%20Laptop", map[string]any{
		"category": "IT", "form_schema": formSchema, "price_cents": 180000,
		"fulfillment": []map[string]string{{"desc": "Order hardware"}, {"desc": "Image and deliver"}},
	}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("item: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// browse is requester-facing
	if rec := r.doAs(t, "requester", "GET", "/api/v1/catalog", nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("browse: %d", rec.Result().StatusCode)
	} else if items := decode(t, rec)["items"].([]any); len(items) != 1 {
		t.Fatalf("items: %v", items)
	}

	// bad form data is a 400, a good order is a 201 pending approval
	bad := r.doAs(t, "requester", "POST", "/api/v1/catalog/orders", map[string]any{
		"reason": "want one", "items": []map[string]any{{"item": "New Laptop", "form_data": map[string]string{"model": "Surface"}}},
	})
	if bad.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("enum violation must be 400, got %d %s", bad.Result().StatusCode, bad.Body.String())
	}
	rec := r.doAs(t, "requester", "POST", "/api/v1/catalog/orders", map[string]any{
		"reason": "starter laptop",
		"items": []map[string]any{{"item": "New Laptop", "quantity": 1,
			"form_data": map[string]string{"model": "T14", "reason": "new hire"}}},
	})
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("order: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	ord := decode(t, rec)
	ordNum := ord["number"].(string)
	if ord["state"] != "pending_approval" {
		t.Fatalf("order state: %v", ord["state"])
	}

	// the agent has no seat on this approval; the manager does
	if rec = r.doAs(t, "agent", "POST", "/api/v1/catalog/orders/"+ordNum+"/approve", map[string]any{}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("non-candidate approve: %d", rec.Result().StatusCode)
	}
	rec = th.h.do(http.MethodPost, "/api/v1/catalog/orders/"+ordNum+"/approve", map[string]any{"comment": "go"}, mgrHeaders, mgrCookies...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("manager approve: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if out := decode(t, rec); out["outcome"] != "approved" {
		t.Fatalf("outcome: %v", out["outcome"])
	}
	rec = r.doAs(t, "requester", "GET", "/api/v1/catalog/orders/"+ordNum, nil)
	if body := decode(t, rec); body["state"] != "fulfilled" {
		t.Fatalf("after approval: %v", body["state"])
	}
	// the requester's inbox filter works
	if rec = r.doAs(t, "requester", "GET", "/api/v1/catalog/orders?mine=true", nil); decode(t, rec)["total"].(float64) < 1 {
		t.Fatalf("mine: %s", rec.Body.String())
	}

	// --- knowledge base ----------------------------------------------------------

	if rec = r.doAs(t, "admin", "PUT", "/api/v1/kb/spaces/IT%20Handbooks", map[string]any{}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("space: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	rec = r.doAs(t, "agent", "POST", "/api/v1/kb/articles", map[string]any{
		"space": "IT Handbooks", "title": "Fix VPN dropouts",
		"body": "Restart the VPN client and renew the certificate when VPN keeps dropping.",
	})
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("article create: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	kbNum := decode(t, rec)["number"].(string)
	// drafts are invisible to requesters
	if rec = r.doAs(t, "requester", "GET", "/api/v1/kb/articles/"+kbNum, nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("draft leak: %d", rec.Result().StatusCode)
	}
	// an agent may submit for review but not wave it through
	if rec = r.doAs(t, "agent", "POST", "/api/v1/kb/articles/"+kbNum+"/transition", map[string]any{"to": "in_review"}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("submit review: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if rec = r.doAs(t, "agent", "POST", "/api/v1/kb/articles/"+kbNum+"/transition", map[string]any{"to": "published"}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent publish must be 403, got %d", rec.Result().StatusCode)
	}
	for _, to := range []string{"approved", "published"} {
		if rec = r.doAs(t, "admin", "POST", "/api/v1/kb/articles/"+kbNum+"/transition", map[string]any{"to": to}); rec.Result().StatusCode != http.StatusOK {
			t.Fatalf("transition %s: %d %s", to, rec.Result().StatusCode, rec.Body.String())
		}
	}
	if rec = r.doAs(t, "requester", "GET", "/api/v1/kb/articles?q=vpn+dropping", nil); decode(t, rec)["total"].(float64) < 1 {
		t.Fatalf("published article must be searchable: %s", rec.Body.String())
	}
	if rec = r.doAs(t, "requester", "POST", "/api/v1/kb/articles/"+kbNum+"/vote", map[string]any{"helpful": true}); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("vote: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/kb/suggest?text=vpn+keeps+dropping", nil); decode(t, rec)["articles"] == nil {
		t.Fatalf("suggest: %s", rec.Body.String())
	}

	// --- AI assist (keyword world) -------------------------------------------------

	if rec = r.doAs(t, "agent", "GET", "/api/v1/ai/status", nil); decode(t, rec)["available"] != false {
		t.Fatalf("ai should report no provider: %s", rec.Body.String())
	}
	rec = r.doAs(t, "agent", "POST", "/api/v1/tickets", map[string]any{
		"type": "incident", "title": "vpn keeps dropping on laptops",
		"description": "the vpn disconnects every few minutes",
	})
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("ticket: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	ticketNum := decode(t, rec)["number"].(string)
	if rec = r.doAs(t, "agent", "GET", "/api/v1/ai/triage/"+ticketNum, nil); decode(t, rec)["engine"] != "keywords" {
		t.Fatalf("triage engine: %s", rec.Body.String())
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/ai/similar/"+ticketNum, nil); rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("similar: %d", rec.Result().StatusCode)
	}
	if rec = r.doAs(t, "agent", "GET", "/api/v1/ai/summary/"+ticketNum, nil); decode(t, rec)["ticket"] != ticketNum {
		t.Fatalf("summary: %s", rec.Body.String())
	}
	// a requester cannot triage someone else's ticket; ticket visibility says
	// "not found" (the honest answer for own-only tickets)
	if rec = r.doAs(t, "requester", "GET", "/api/v1/ai/triage/"+ticketNum, nil); rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("triage visibility: %d", rec.Result().StatusCode)
	}
}
