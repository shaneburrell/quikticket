package mcpsrv

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/emailin"
	exportsvc "github.com/shaneburrell/quikticket/internal/export"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/imports"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/onboarding"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/reports"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// mcpUser inserts a membership for a role and returns the user id.
func mcpUser(t *testing.T, pool *pgxpool.Pool, tenantID, role string) string {
	t.Helper()
	suffix := uuid.NewString()[:8]
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1,$2,'x') RETURNING id`,
		role+"-"+suffix+"@example.test", role).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

// mcpActor is what a resolved MCP identity looks like for a tool call.
func mcpActor(userID, tenantID, role string) tenant.Actor {
	return tenant.Actor{
		UserID: userID, TenantID: tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "mcp",
	}
}

// mcpFixture is one tenant with the shipped workflow and an agent plus a requester.
// Several identities can open sessions against the same fixture, which is what makes
// "can this role do this?" tests possible.
type mcpFixture struct {
	t           *testing.T
	cfg         *config.Config
	pool        *pgxpool.Pool
	tenantID    string
	adminID     string
	agentID     string
	requesterID string
}

func newMCPFixture(t *testing.T) *mcpFixture {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for MCP database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()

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

	suffix := uuid.NewString()[:8]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name) VALUES ($1,$2) RETURNING id`,
		"mc"+suffix, "MCP Tenant "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) })
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}
	return &mcpFixture{
		t: t, cfg: cfg, pool: pool, tenantID: tenantID,
		adminID:     mcpUser(t, pool, tenantID, "admin"),
		agentID:     mcpUser(t, pool, tenantID, "agent"),
		requesterID: mcpUser(t, pool, tenantID, "requester"),
	}
}

// mcpEnv is an MCP session plus the identity it is acting as.
type mcpEnv struct {
	t           *testing.T
	session     *mcp.ClientSession
	tenantID    string
	agentID     string
	requesterID string
	fixture     *mcpFixture
}

// session connects an in-process MCP client whose static identity is the named actor,
// mirroring what `quikticket mcp --stdio --token …` does for a desktop client.
func (f *mcpFixture) session(t *testing.T, identity string) *mcpEnv {
	t.Helper()
	var actor tenant.Actor
	switch identity {
	case "admin":
		actor = mcpActor(f.adminID, f.tenantID, tenant.RoleAdmin)
	case "agent":
		actor = mcpActor(f.agentID, f.tenantID, tenant.RoleAgent)
	case "requester":
		actor = mcpActor(f.requesterID, f.tenantID, tenant.RoleRequester)
	case "scoped":
		// An agent token narrowed to read-only, which is exactly what a scoped API token
		// can do over REST — the point of having a single authorization path.
		actor = mcpActor(f.agentID, f.tenantID, tenant.RoleAgent)
		actor.Scopes = []string{authz.TicketsRead}
	default:
		t.Fatalf("unknown identity %q", identity)
	}

	routingSvc := routing.New(f.cfg, f.pool, testLogger())
	slaSvc := sla.New(f.cfg, f.pool, testLogger(), nil)
	auditSvc := audit.New(f.cfg, f.pool, testLogger())
	ticketSvc := tickets.New(f.cfg, f.pool, testLogger())
	ticketSvc.WithAudit(auditSvc)
	ticketSvc.SetRouter(routingSvc)
	ticketSvc.SetSLA(slaSvc)
	cmdbSvc := cmdb.New(f.cfg, f.pool, testLogger())
	changeSvc := change.New(f.cfg, f.pool, testLogger())
	problemSvc := problem.New(f.cfg, f.pool, testLogger())
	aiSvc := ai.New(f.cfg, f.pool, testLogger())
	kbSvc := kb.New(f.cfg, f.pool, testLogger())
	kbSvc.SetAI(aiSvc)
	aiSvc.SetTickets(ticketSvc)
	catalogSvc := catalog.New(f.cfg, f.pool, testLogger(), ticketSvc, changeSvc)
	deps := Deps{
		Logger:         testLogger(),
		Cfg:            f.cfg,
		Pool:           f.pool,
		Tickets:        ticketSvc,
		Routing:        routingSvc,
		Notify:         notify.New(f.cfg, f.pool, testLogger()),
		SLA:            slaSvc,
		CMDB:           cmdbSvc,
		Change:         changeSvc,
		Problem:        problemSvc,
		Oncall:         oncall.New(f.cfg, f.pool, testLogger(), routingSvc),
		EmailIn:        emailin.New(f.cfg, f.pool, testLogger(), ticketSvc),
		Imports:        imports.New(f.cfg, f.pool, ticketSvc),
		Export:         exportsvc.New(f.pool, nil),
		Onboarding:     onboarding.New(f.pool),
		Features:       features.New(f.pool),
		Catalog:        catalogSvc,
		KB:             kbSvc,
		AI:             aiSvc,
		Reports:        reports.New(f.cfg, f.pool, testLogger()),
		Audit:          auditSvc,
		StaticIdentity: &Identity{Actor: actor, Grant: authz.GrantFor(actor, nil)},
	}
	server := Build(deps)
	client := mcp.NewClient(&mcp.Implementation{Name: "quikticket-test", Version: "0.0.0"}, nil)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &mcpEnv{t: t, session: session, tenantID: f.tenantID, agentID: f.agentID, requesterID: f.requesterID, fixture: f}
}

// newMCPEnv is the one-identity shortcut most tests want.
func newMCPEnv(t *testing.T, identity string) *mcpEnv {
	t.Helper()
	return newMCPFixture(t).session(t, identity)
}

// callTool invokes a tool and decodes its structured payload into out. A tool error makes
// the test fail unless the caller used callToolError.
func (e *mcpEnv) callTool(tool string, args any, out any) {
	e.t.Helper()
	res, err := e.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		e.t.Fatalf("CallTool(%s): %v", tool, err)
	}
	if res.IsError {
		e.t.Fatalf("tool %s failed: %s", tool, toolText(res))
	}
	if err := json.Unmarshal([]byte(toolText(res)), out); err != nil {
		e.t.Fatalf("tool %s returned %q: %v", tool, toolText(res), err)
	}
}

// callToolError asserts the tool refused, and returns the explanation an agent would read.
func (e *mcpEnv) callToolError(tool string, args any) string {
	e.t.Helper()
	res, err := e.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		e.t.Fatalf("CallTool(%s): %v", tool, err)
	}
	if !res.IsError {
		e.t.Fatalf("tool %s should have been refused, got %s", tool, toolText(res))
	}
	return toolText(res)
}

// toolText renders a result the way a model sees it: the structured payload when the
// tool produced one (the SDK also mirrors it as text, so reading both would duplicate),
// otherwise the text blocks.
func toolText(res *mcp.CallToolResult) string {
	if !res.IsError && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			return string(raw)
		}
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestMCPTicketLifecycle(t *testing.T) {
	e := newMCPEnv(t, "agent")

	var schema schemaOut
	e.callTool("ticket_schema", struct{}{}, &schema)
	if len(schema.Types) != 3 {
		t.Fatalf("expected 3 types, got %d", len(schema.Types))
	}
	var incident *schemaTypeOut
	for i := range schema.Types {
		if schema.Types[i].Name == "incident" {
			incident = &schema.Types[i]
		}
	}
	if incident == nil || len(incident.Statuses) == 0 || len(incident.Transitions) == 0 {
		t.Fatalf("incident workflow missing from the schema: %+v", incident)
	}
	if len(incident.Fields) == 0 {
		t.Error("custom fields missing from the schema — agents cannot guess them")
	}

	var created ticketSummaryOut
	e.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "VPN drops between floors",
		"impact": "high", "urgency": "critical", "tags": []string{"vpn"},
		"custom_fields": map[string]any{"site": "emea"},
		"comment":       "Three reports in an hour.",
	}, &created)
	// Numbers come from the ticket type's prefix, not the tenant's legacy one.
	if !strings.HasPrefix(created.Number, "INC-") {
		t.Errorf("number = %q, want INC-…", created.Number)
	}
	if created.Priority != "critical" {
		t.Errorf("priority = %q, want critical", created.Priority)
	}

	var detail ticketDetailOut
	e.callTool("ticket_get", map[string]any{"id": created.Number}, &detail)
	if len(detail.Comments) != 1 {
		t.Errorf("opening comment missing: %+v", detail.Comments)
	}
	if len(detail.CanTransitionTo) == 0 {
		t.Error("ticket_get should list the moves this caller can take")
	}
	// Unknown ids and other tenants' numbers read the same.
	e.callToolError("ticket_get", map[string]any{"id": "INC-9999"})

	e.callTool("ticket_update", map[string]any{"id": created.ID, "urgency": "low", "tags": []string{"vpn", "wifi"}}, &created)
	if created.Urgency != "low" {
		t.Errorf("urgency not updated: %+v", created)
	}

	var comment commentOut
	e.callTool("ticket_comment_add", map[string]any{"id": created.ID, "body": "Rolling back the controller", "visibility": "internal"}, &comment)
	if comment.Visibility != "internal" {
		t.Errorf("visibility = %q", comment.Visibility)
	}

	// An illegal move explains itself instead of just failing.
	msg := e.callToolError("ticket_transition", map[string]any{"id": created.ID, "to": "closed"})
	if !strings.Contains(msg, "in_progress") {
		t.Errorf("the refusal should name the legal moves, got %q", msg)
	}
	e.callTool("ticket_transition", map[string]any{"id": created.ID, "to": "in_progress"}, &detail)

	// Closing is destructive enough to demand confirm:true.
	msg = e.callToolError("ticket_transition", map[string]any{
		"id": created.ID, "to": "resolved", "comment": "fixed",
		"fields": map[string]any{"assignee_id": e.agentID, "custom": map[string]any{"resolution_code": "fully_resolved"}},
	})
	if !strings.Contains(msg, "confirm") {
		t.Errorf("expected a confirm prompt, got %q", msg)
	}
	e.callTool("ticket_transition", map[string]any{
		"id": created.ID, "to": "resolved", "confirm": true, "comment": "fixed",
		"fields": map[string]any{"assignee_id": e.agentID, "custom": map[string]any{"resolution_code": "fully_resolved"}},
	}, &detail)
	if detail.Ticket.Status != "resolved" {
		t.Errorf("status = %q, want resolved", detail.Ticket.Status)
	}
}

func TestMCPSearchAndQueue(t *testing.T) {
	e := newMCPEnv(t, "agent")
	for i := 0; i < 4; i++ {
		var out ticketSummaryOut
		e.callTool("ticket_create", map[string]any{
			"type": "incident", "title": "printer jam on floor " + string(rune('a'+i)),
			"tags": []string{"printer"}, "impact": "medium", "urgency": "low",
			"assignee_id": e.agentID,
		}, &out)
	}
	var out ticketSummaryOut
	e.callTool("ticket_create", map[string]any{
		"type": "service_request", "title": "second monitor",
	}, &out)

	var search searchOut
	e.callTool("tickets_search", map[string]any{"tag": []string{"printer"}}, &search)
	if search.Count != 4 {
		t.Errorf("tag search returned %d, want 4", search.Count)
	}
	e.callTool("tickets_search", map[string]any{"q": "monitor"}, &search)
	if search.Count != 1 {
		t.Errorf("text search returned %d, want 1", search.Count)
	}
	e.callTool("tickets_search", map[string]any{"assignee": "me", "open": true, "limit": 3}, &search)
	if search.Count != 3 || search.NextCursor == "" {
		t.Errorf("assignee=me should page: count=%d cursor=%q", search.Count, search.NextCursor)
	}
	e.callTool("tickets_search", map[string]any{"assignee": "me", "limit": 10, "sort": "number", "dir": "asc"}, &search)
	if search.Count != 4 {
		t.Errorf("all my tickets = %d, want 4", search.Count)
	}
	e.callTool("tickets_search", map[string]any{"assignee": "none"}, &search)
	if search.Count != 1 {
		t.Errorf("unassigned = %d, want 1", search.Count)
	}

	var q queueOut
	e.callTool("tickets_my_queue", map[string]any{}, &q)
	// OpenForMe counts everything that concerns the caller (assigned to me or opened by
	// me): here all five, four assigned plus the unassigned one I raised myself.
	if len(q.Assigned) != 4 || q.OpenForMe != 5 || len(q.Unassigned) != 1 {
		t.Errorf("queue buckets wrong: assigned=%d open=%d unassigned=%d",
			len(q.Assigned), q.OpenForMe, len(q.Unassigned))
	}
}

func TestMCPRequesterIsRestricted(t *testing.T) {
	fixture := newMCPFixture(t)
	agent := fixture.session(t, "agent")
	var theirs ticketSummaryOut
	agent.callTool("ticket_create", map[string]any{"type": "incident", "title": "another user's ticket"}, &theirs)

	e := fixture.session(t, "requester")
	var mine ticketSummaryOut
	e.callTool("ticket_create", map[string]any{"type": "incident", "title": "my own ticket"}, &mine)

	// Other people's tickets do not exist for a requester.
	e.callToolError("ticket_get", map[string]any{"id": theirs.Number})

	var search searchOut
	e.callTool("tickets_search", map[string]any{}, &search)
	if search.Count != 1 || search.Tickets[0].Number != mine.Number {
		t.Errorf("requester saw %d tickets, want only their own", search.Count)
	}

	// The requester role may not transition or assign, even its own ticket.
	e.callToolError("ticket_transition", map[string]any{"id": mine.ID, "to": "in_progress"})
	e.callToolError("ticket_update", map[string]any{"id": mine.ID, "assignee_id": agent.agentID})

	// Work notes are staff-only.
	e.callToolError("ticket_comment_add", map[string]any{"id": mine.ID, "body": "note", "visibility": "internal"})
	// Public replies are fine.
	var c commentOut
	e.callTool("ticket_comment_add", map[string]any{"id": mine.ID, "body": "any update?"}, &c)
}

func TestMCPTokenScopesNarrowTheTools(t *testing.T) {
	fixture := newMCPFixture(t)
	e := fixture.session(t, "scoped")

	var created ticketSummaryOut
	fixture.session(t, "agent").callTool("ticket_create",
		map[string]any{"type": "incident", "title": "something to read"}, &created)

	// tickets:read survived the narrowing, so reading works…
	var search searchOut
	e.callTool("tickets_search", map[string]any{}, &search)
	if search.Count == 0 {
		t.Error("a tickets:read token should still be able to search")
	}
	// …and tickets:create did not survive. Scopes narrow; they never widen.
	msg := e.callToolError("ticket_create", map[string]any{"type": "incident", "title": "should be refused"})
	if !strings.Contains(msg, "tickets:create") {
		t.Errorf("refusal should name the missing permission, got %q", msg)
	}
}

func TestMCPBulkUpdateReportsPerRow(t *testing.T) {
	e := newMCPEnv(t, "agent")
	var ids []string
	for i := 0; i < 2; i++ {
		var out ticketSummaryOut
		e.callTool("ticket_create", map[string]any{"type": "incident", "title": "bulk item " + string(rune('a'+i))}, &out)
		ids = append(ids, out.ID)
	}
	ids = append(ids, uuid.NewString())

	var res bulkOut
	e.callTool("ticket_bulk_update", map[string]any{"ids": ids, "assignee_id": e.agentID}, &res)
	if res.Requested != 3 || res.Succeeded != 2 || res.Failed != 1 {
		t.Errorf("bulk result = %+v, want 3 requested / 2 ok / 1 failed", res)
	}

	// Bulk must not become a side door around the workflow.
	var res2 bulkOut
	e.callTool("ticket_bulk_update", map[string]any{"ids": ids[:1], "status": "closed"}, &res2)
	if res2.Succeeded != 0 {
		t.Errorf("bulk close should be blocked by the workflow guards: %+v", res2)
	}
}

func TestMCPTicketToolsAreAdvertised(t *testing.T) {
	e := newMCPEnv(t, "agent")
	res, err := e.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, tool := range res.Tools {
		have[tool.Name] = true
	}
	for _, want := range []string{
		"ticket_schema", "tickets_search", "ticket_get", "tickets_my_queue",
		"ticket_create", "ticket_update", "ticket_comment_add", "ticket_transition",
		"ticket_bulk_update",
	} {
		if !have[want] {
			t.Errorf("tool %q missing from the MCP surface", want)
		}
	}
}
