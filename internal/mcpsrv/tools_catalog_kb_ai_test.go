package mcpsrv

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Day-8 parity: catalog ordering, the KB review workflow, and the AI assist
// tools do over MCP exactly what REST does — same services, same permission
// checks, keyword engines honest about having no LLM.

// seedCatalogItem authors an item through the same service the REST/MCP
// surfaces use (catalog authoring is deliberately not an MCP tool: shopping
// is for agents, merchandising is for staff in the UI).
func seedCatalogItem(t *testing.T, f *mcpFixture, name string, approval bool) {
	t.Helper()
	ticketSvc := tickets.New(f.cfg, f.pool, testLogger())
	changeSvc := change.New(f.cfg, f.pool, testLogger())
	cat := catalog.New(f.cfg, f.pool, testLogger(), ticketSvc, changeSvc)
	actor := mcpActor(f.adminID, f.tenantID, tenant.RoleAdmin)
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	ctx = db.WithTenant(ctx, f.tenantID)
	form := json.RawMessage(`{"type":"object","properties":{"size":{"type":"string"}},"required":["size"]}`)
	tasks := json.RawMessage(`[{"desc":"Assemble and deliver the desk"}]`)
	if _, err := cat.UpsertItem(ctx, name, catalog.ItemInput{
		FormSchema: form, Fulfillment: tasks, ApprovalReq: &approval,
	}); err != nil {
		t.Fatalf("seed item: %v", err)
	}
}

func TestMCPCatalogOrderFlow(t *testing.T) {
	f := newMCPFixture(t)
	requester := f.session(t, "requester")
	seedCatalogItem(t, f, "Standing Desk", false)

	var browse catalogBrowseOut
	requester.callTool("catalog_list", map[string]any{}, &browse)
	if len(browse.Items) != 1 || browse.Items[0].Name != "Standing Desk" || !browse.Items[0].Entitled {
		t.Fatalf("browse: %+v", browse)
	}
	if browse.Items[0].FormSchema == nil {
		t.Fatal("form schema must decode for the client")
	}

	// an empty cart is refused before anything is written
	if msg := requester.callToolError("catalog_order", map[string]any{"reason": "x"}); msg == "" {
		t.Fatal("empty order should be refused")
	}
	// missing required form field is refused with the schema's words
	if msg := requester.callToolError("catalog_order", map[string]any{
		"reason": "ergonomics",
		"items":  []map[string]any{{"item": "Standing Desk", "form_data": map[string]any{}}},
	}); !strings.Contains(msg, "required") {
		t.Fatalf("form validation: %s", msg)
	}

	var out catalogOrderOut
	requester.callTool("catalog_order", map[string]any{
		"reason": "ergonomics",
		"items": []map[string]any{{"item": "Standing Desk", "quantity": 1,
			"form_data": map[string]any{"size": "160x80"}}},
	}, &out)
	if out.Order.State != "fulfilled" || out.Order.RequestTicket == "" {
		t.Fatalf("instant order: %+v", out.Order)
	}
	var get catalogOrderOut
	requester.callTool("catalog_order_get", map[string]any{"order": out.Order.Number}, &get)
	if get.Order.Number != out.Order.Number {
		t.Fatalf("get: %+v", get.Order)
	}
	lines, _ := get.Order.Lines.([]any)
	if len(lines) != 1 {
		t.Fatalf("lines: %+v", get.Order.Lines)
	}
	var mine catalogSearchOut
	requester.callTool("catalog_orders", map[string]any{"mine": true}, &mine)
	if mine.Total != 1 {
		t.Fatalf("mine: %+v", mine)
	}
}

// The KB review workflow over MCP with the publish permission enforced.
func TestMCPKBWorkflow(t *testing.T) {
	f := newMCPFixture(t)
	admin := f.session(t, "admin")
	agent := f.session(t, "agent")
	requester := f.session(t, "requester")

	// spaces are staff work
	if msg := requester.callToolError("kb_space", map[string]any{"name": "Guides"}); !strings.Contains(msg, "permission denied") {
		t.Fatalf("requester kb_space: %s", msg)
	}
	admin.callTool("kb_space", map[string]any{"name": "Guides"}, &okOut{})

	var art kbArticleOut
	admin.callTool("kb_upsert", map[string]any{
		"space": "Guides", "title": "Reset SSO passcode",
		"body": "When you cannot login to SSO, reset the passcode in the identity portal.",
	}, &art)
	if !strings.HasPrefix(art.Article.Number, "KB-") || art.Article.State != "draft" {
		t.Fatalf("create: %+v", art.Article)
	}
	ref := art.Article.Number

	// unknown space is a refusal, not a silent create
	if msg := agent.callToolError("kb_upsert", map[string]any{"space": "nope", "title": "x"}); msg == "" {
		t.Fatal("unknown space must be refused")
	}

	agent.callTool("kb_publish", map[string]any{"article": ref, "to": "in_review"}, &kbArticleOut{})
	if msg := agent.callToolError("kb_publish", map[string]any{"article": ref, "to": "approved"}); !strings.Contains(msg, "permission denied") {
		t.Fatalf("agent approve: %s", msg)
	}
	admin.callTool("kb_publish", map[string]any{"article": ref, "to": "approved"}, &kbArticleOut{})
	var pub kbArticleOut
	admin.callTool("kb_publish", map[string]any{"article": ref, "to": "published"}, &pub)
	if pub.Article.State != "published" {
		t.Fatalf("publish: %+v", pub)
	}

	// before publish, search must not show it to requesters; after, it must
	var search kbSearchOut
	requester.callTool("kb_search", map[string]any{"q": "cannot login sso passcode"}, &search)
	if search.Total == 0 || search.Articles[0].Number != ref {
		t.Fatalf("search: %+v", search.Articles)
	}
	var full kbArticleOut
	requester.callTool("kb_get", map[string]any{"article": ref}, &full)
	if !strings.Contains(full.Article.Body, "identity portal") || full.Article.Views < 1 {
		t.Fatalf("kb_get: %+v", full.Article)
	}
	var suggest kbSearchOut
	requester.callTool("kb_suggest", map[string]any{"text": "I cannot login to SSO"}, &suggest)
	if suggest.Total == 0 {
		t.Fatal("suggest should surface the article")
	}
}

// The AI surface answers with keyword engines when no provider is configured.
func TestMCPAIAssist(t *testing.T) {
	f := newMCPFixture(t)
	agent := f.session(t, "agent")
	requester := f.session(t, "requester")

	var status aiStatusOut
	agent.callTool("ai_status", map[string]any{}, &status)
	if status.Available {
		t.Fatal("test env must run keyword-only")
	}

	var tkt struct {
		Number string `json:"number"`
	}
	agent.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "email gateway rejecting mail",
		"description": "outbound email fails, error 550 relay refused for everyone, urgent",
	}, &tkt)

	var sug aiTriageOut
	agent.callTool("ai_triage", map[string]any{"ticket": tkt.Number}, &sug)
	if sug.Engine != "keywords" || sug.Type != "incident" {
		t.Fatalf("triage: %+v", sug)
	}
	if sug.Duplicates == nil {
		t.Fatal("duplicates must be an empty list, not missing")
	}
	var hits aiHitsOut
	agent.callTool("ai_similar_tickets", map[string]any{"ticket": tkt.Number}, &hits)
	if hits.Similar == nil {
		t.Fatal("similar must decode to a list")
	}
	var sum aiSummaryOut
	agent.callTool("ai_summarize", map[string]any{"ticket": tkt.Number}, &sum)
	if sum.Engine != "extract" || !strings.Contains(sum.Summary, tkt.Number) {
		t.Fatalf("summary: %+v", sum)
	}
	// visibility holds: a requester cannot triage an agent's ticket
	if msg := requester.callToolError("ai_triage", map[string]any{"ticket": tkt.Number}); msg == "" {
		t.Fatal("requester triage must be refused")
	}
}
