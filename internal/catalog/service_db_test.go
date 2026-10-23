package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// env is one isolated tenant wired the way the CLI wires production: catalog
// over the tickets + change services, sharing the same actor authz path.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	catalog  *Service
	tickets  *tickets.Service
	change   *change.Service
	tenantID string
	users    map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("QT_TEST_LOGS") != "" {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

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

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'REQ') RETURNING id`,
		"ct"+suffix, "Catalog "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("default workflow: %v", err)
	}

	e := &env{t: t, pool: pool, cfg: cfg, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "manager", "agent", "requester"} {
		var id string
		email := role + "-" + suffix + "@example.test"
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
			RETURNING id`, email, role+" user").Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", role, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
			t.Fatalf("membership: %v", err)
		}
		e.users[role] = id
	}

	ticketSvc := tickets.New(cfg, pool, logger)
	changeSvc := change.New(cfg, pool, logger)
	e.tickets, e.change = ticketSvc, changeSvc
	e.catalog = New(cfg, pool, logger, ticketSvc, changeSvc)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	actor := tenant.Actor{UserID: e.users[role], TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

// asNew inserts another member of role and returns their actor context.
func (e *env) asNew(role, label string) context.Context {
	e.t.Helper()
	suffix := uuid.NewString()[:8]
	email := label + "-" + suffix + "@example.test"
	var id string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
		RETURNING id`, email, label).Scan(&id); err != nil {
		e.t.Fatalf("create %s: %v", label, err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`,
		e.tenantID, id, role); err != nil {
		e.t.Fatal(err)
	}
	actor := tenant.Actor{UserID: id, TenantID: e.tenantID, Role: role,
		Email: email, Name: label, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

var laptopForm = json.RawMessage(`{"type":"object","properties":{
	"model":{"type":"string","enum":["MacBook Pro 16","ThinkPad T14"]},
	"reason":{"type":"string"}},"required":["model","reason"]}`)

func (e *env) seedLaptop(t *testing.T) {
	t.Helper()
	tasks := json.RawMessage(`[{"desc":"Order hardware"},{"desc":"Image and enroll"},{"desc":"Deliver"}]`)
	if _, err := e.catalog.UpsertCategory(e.as("admin"), "IT", "", "", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.UpsertItem(e.as("admin"), "New Laptop", ItemInput{
		Category: "IT", FormSchema: laptopForm, Fulfillment: tasks, Generates: "ticket",
	}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) order(who context.Context, form map[string]any) (repo.CatalogOrder, error) {
	formJSON, _ := json.Marshal(form)
	return e.catalog.Order(who, OrderInput{
		Reason: "test order",
		Items:  []OrderLine{{Item: "New Laptop", Quantity: 1, FormData: formJSON}},
	})
}

// The Day-8 acceptance line: ordering "New Laptop" creates a parent request
// + waits for a manager; approval spawns the fulfillment task tickets under
// the parent, and the order completes.
func TestOrderApprovalFulfillment(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)

	form := map[string]any{"model": "ThinkPad T14", "reason": "starter seat"}
	formJSON, _ := json.Marshal(form)
	o, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "Zoe joins Monday",
		Items:  []OrderLine{{Item: "New Laptop", Quantity: 1, FormData: formJSON}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.State != "pending_approval" || o.RequestTicketNum == "" {
		t.Fatalf("order after submit: %+v", o)
	}
	if len(o.Items) != 1 || o.Items[0].ItemName != "New Laptop" {
		t.Fatalf("lines: %+v", o.Items)
	}
	// parent REQ ticket exists and is visible to its requester
	if _, err := e.tickets.Get(e.as("requester"), o.RequestTicketNum); err != nil {
		t.Fatalf("parent ticket: %v", err)
	}

	// the manager finds the pending order and approves it
	orders, total, err := e.catalog.Search(e.as("manager"), OrderFilter{State: "pending_approval"})
	if err != nil || total != 1 || orders[0].Number != o.Number {
		t.Fatalf("pending list: %v %+v", err, orders)
	}
	got, outcome, err := e.catalog.Decide(e.as("manager"), o.Number, true, "approved, order it")
	if err != nil || outcome != "approved" {
		t.Fatalf("decide: %v %s", err, outcome)
	}
	if got.State != "fulfilled" {
		t.Fatalf("after approval: %+v", got)
	}

	// three stamped tasks → three child tickets, linked to the parent REQ
	links, err := e.tickets.Links(e.as("manager"), o.RequestTicketNum)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) < 3 {
		t.Fatalf("expected 3 linked child tickets, got %+v", links)
	}
	// child carries the form context for whoever picks it up
	details, err := e.pool.Exec(context.Background(), `SELECT count(*) FROM ticket_links
		WHERE tenant_id = $1 AND kind = 'parent_of'`, e.tenantID)
	if err != nil || details.RowsAffected() == 0 {
		t.Fatal("parent_of links missing")
	}
	// the requester heard about it
	var n int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM outbox_events WHERE tenant_id = $1
		  AND event_type IN ('catalog.order_approved','catalog.order_fulfilled')`, e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("expected approve+fulfill events, got %d", n)
	}
}

// Rejection and self-cancellation both clear the CAB queue item; strangers
// cannot cancel someone else's order.
func TestRejectAndCancel(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	form, _ := json.Marshal(map[string]any{"model": "MacBook Pro 16", "reason": "refresh"})

	o, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "old laptop died", Items: []OrderLine{{Item: "New Laptop", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.Cancel(e.as("agent"), o.Number); errors.Is(err, nil) {
		t.Fatal("a stranger must not cancel someone's order")
	}
	if _, err := e.catalog.Cancel(e.as("requester"), o.Number); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, true, ""); !errors.Is(err, ErrState) {
		t.Fatalf("deciding a cancelled order: %v", err)
	}

	o2, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "second try", Items: []OrderLine{{Item: "New Laptop", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := e.catalog.Decide(e.as("manager"), o2.Number, false, "no budget this month"); err != nil || outcome != "rejected" {
		t.Fatalf("reject: %v %s", err, outcome)
	}
	got, err := e.catalog.Get(e.as("manager"), o2.Number)
	if err != nil || got.State != "rejected" {
		t.Fatalf("after reject: %v %+v", err, got)
	}
	// rejecting again is a state error, and the audit tells the story
	if _, _, err := e.catalog.Decide(e.as("manager"), o2.Number, false, ""); !errors.Is(err, ErrState) {
		t.Fatalf("double reject: %v", err)
	}
	rows, err := e.catalog.Audit(e.as("manager"), o2.Number)
	if err != nil || len(rows) < 2 {
		t.Fatalf("audit: %v %+v", err, rows)
	}
}

// Items that skip approval fulfill immediately — the parking pass never
// waits for a human.
func TestApprovalFreeInstant(t *testing.T) {
	e := newEnv(t)
	noAppr := false
	tasks := json.RawMessage(`[{"desc":"Print pass"}]`)
	if _, err := e.catalog.UpsertItem(e.as("admin"), "Visitor Pass", ItemInput{
		ApprovalReq: &noAppr, Fulfillment: tasks,
	}); err != nil {
		t.Fatal(err)
	}
	form, _ := json.Marshal(map[string]any{"visitor": "Dana"})
	o, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "guest", Items: []OrderLine{{Item: "Visitor Pass", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if o.State != "fulfilled" {
		t.Fatalf("no-approval order should fulfill at once: %+v", o)
	}
	if o.RequestTicketID == "" {
		t.Fatal("instant order created no parent request")
	}
	tk, err := e.tickets.Get(e.as("admin"), o.RequestTicketID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != "in_progress" {
		t.Fatalf("instant order left %s in %s; want in_progress", o.Number, tk.Status)
	}
	links, err := e.tickets.Links(e.as("admin"), o.RequestTicketID)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].Kind != "parent_of" {
		t.Fatalf("parent should be linked to the child task before fulfillment returns, got %+v", links)
	}
	var parentFirst bool
	if err := e.pool.QueryRow(context.Background(), `
		SELECT p.created_at <= c.created_at
		FROM ticket_links l
		JOIN tickets p ON p.id = l.source_id
		JOIN tickets c ON c.id = l.target_id
		WHERE l.tenant_id = $1 AND l.kind = 'parent_of' AND p.id = $2::uuid`,
		e.tenantID, o.RequestTicketID).Scan(&parentFirst); err != nil || !parentFirst {
		t.Fatalf("parent request was not created before its child: %v", err)
	}
}

// Entitlements gate who may order: a manager-only item is invisible-ticket
// for requesters (browse says so, ordering refuses).
func TestEntitlements(t *testing.T) {
	e := newEnv(t)
	if _, err := e.catalog.UpsertItem(e.as("admin"), "Malformed Entitlements", ItemInput{
		Entitlements: json.RawMessage(`{"kind":"role","ref":"manager"}`),
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong-shaped entitlements should be rejected: %v", err)
	}
	if _, err := e.catalog.UpsertItem(e.as("admin"), "Admin Tool", ItemInput{
		Entitlements: json.RawMessage(`[{"kind":"role","ref":"manager"}]`),
		ApprovalReq:  boolp(false),
	}); err != nil {
		t.Fatal(err)
	}
	_, items, err := e.catalog.Browse(e.as("requester"))
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Name == "Admin Tool" && it.Entitled {
			t.Fatal("requester should not be entitled to the manager-only item")
		}
	}
	_, err = e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "want", Items: []OrderLine{{Item: "Admin Tool"}}})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("entitlement refusal expected: %v", err)
	}
	if _, err := e.catalog.Order(e.as("manager"), OrderInput{
		Reason: "mine", Items: []OrderLine{{Item: "Admin Tool"}}}); err != nil {
		t.Fatalf("manager entitled: %v", err)
	}
}

// The JSON Schema subset is enforced: required and enum both reject bad form
// data before an order exists.
func TestFormValidation(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	if _, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing required: %v", err)
	}
	if _, err := e.order(e.as("requester"), map[string]any{"model": "Surface", "reason": "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad enum: %v", err)
	}
}

// "Firewall Rule Change" generates a draft standard change through the Day-7
// pre-approved model — the catalog is a change front-door, not only tickets.
func TestChangeGeneratingItem(t *testing.T) {
	e := newEnv(t)
	if _, err := e.change.UpsertModel(e.as("admin"), "Firewall Rule", change.ModelInput{
		RiskCap: "moderate", ImplPlan: "apply via IaC", BackoutPlan: "revert IaC",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.UpsertItem(e.as("admin"), "Firewall Rule Change", ItemInput{
		Generates: "change", GenConfig: json.RawMessage(`{"change_model":"Firewall Rule"}`),
		ApprovalReq: boolp(false),
	}); err != nil {
		t.Fatal(err)
	}
	form, _ := json.Marshal(map[string]any{"rule": "web → db:5432", "reason": "analytics"})
	o, err := e.catalog.Order(e.as("admin"), OrderInput{
		Reason: "open analytics path", Items: []OrderLine{{Item: "Firewall Rule Change", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	changes, total, err := e.change.Search(e.as("admin"), repo.ChangeFilter{})
	if err != nil || total == 0 {
		t.Fatalf("expected a generated change: %v %d", err, total)
	}
	found := false
	for _, c := range changes {
		if strings.Contains(c.ShortDesc, o.Number) {
			found = true
		}
	}
	if !found {
		t.Fatalf("generated change is not tied to %s: %+v", o.Number, changes)
	}
	// The parent REQ is the order's paperwork. The line itself must not also
	// open a service-request — generates is exclusive.
	var tickets int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM tickets WHERE tenant_id = $1 AND $2 = ANY(tags)`,
		e.tenantID, strings.ToLower(o.Number)).Scan(&tickets); err != nil {
		t.Fatal(err)
	}
	if tickets != 1 {
		t.Fatalf("change-generating line also opened a ticket: %d tickets tagged %s", tickets, o.Number)
	}
	got, err := e.catalog.Get(e.as("admin"), o.Number)
	if err != nil || len(got.Items) != 1 {
		t.Fatalf("order: %v %+v", err, got)
	}
	tasks := string(got.Items[0].Tasks)
	if !strings.Contains(tasks, `"change"`) || strings.Contains(tasks, `"ticket"`) {
		t.Fatalf("line should record the change and no ticket: %s", tasks)
	}
}

// requesters only ever see their own orders.
func TestOrderVisibility(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	form, _ := json.Marshal(map[string]any{"model": "ThinkPad T14", "reason": "mine"})
	o, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "mine", Items: []OrderLine{{Item: "New Laptop", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, total, err := e.catalog.Search(e.as("requester"), OrderFilter{}); err != nil || total != 1 {
		t.Fatalf("requester sees own: %v %d", err, total)
	}
	// Get and Audit use the same requester scope as Search. A second
	// requester with catalog:read must not see form_data or the history;
	// catalog:manage still can.
	other := e.asNew("requester", "other-requester")
	if _, err := e.catalog.Get(other, o.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other requester Get: %v", err)
	}
	if rows, err := e.catalog.Audit(other, o.Number); !errors.Is(err, ErrNotFound) || len(rows) != 0 {
		t.Fatalf("other requester Audit: %v %+v", err, rows)
	}
	got, err := e.catalog.Get(e.as("manager"), o.Number)
	if err != nil || !strings.Contains(string(got.Items[0].FormData), "mine") {
		t.Fatalf("catalog:manage Get: %v %+v", err, got)
	}
	if rows, err := e.catalog.Audit(e.as("manager"), o.Number); err != nil || len(rows) == 0 {
		t.Fatalf("catalog:manage Audit: %v %+v", err, rows)
	}
	if mine, err := e.catalog.Get(e.as("requester"), o.Number); err != nil || mine.Number != o.Number {
		t.Fatalf("requester Get own: %v %+v", err, mine)
	}
	// the admin orders too; the requester still sees only one
	if _, err := e.catalog.Order(e.as("admin"), OrderInput{
		Reason: "admin", Items: []OrderLine{{Item: "New Laptop", FormData: form}}}); err != nil {
		t.Fatal(err)
	}
	if _, total, err := e.catalog.Search(e.as("requester"), OrderFilter{}); err != nil || total != 1 {
		t.Fatalf("requester must not see the admin's order: %v %d", err, total)
	}
	if _, total, err := e.catalog.Search(e.as("admin"), OrderFilter{}); err != nil || total != 2 {
		t.Fatalf("admin sees all: %v %d", err, total)
	}
}

// Two managers: the one who placed the order cannot approve it. Admins may
// override (authz.AdminAll), matching change.Decide.
func TestDecideRejectsSelfApproval(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	other := e.asNew("manager", "other-manager")
	form, _ := json.Marshal(map[string]any{"model": "ThinkPad T14", "reason": "I am a manager"})
	o, err := e.catalog.Order(e.as("manager"), OrderInput{
		Reason: "self", Items: []OrderLine{{Item: "New Laptop", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if o.State != "pending_approval" {
		t.Fatalf("order with a second manager must wait: %+v", o)
	}
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, true, "mine"); !errors.Is(err, repo.ErrNotCandidate) {
		t.Fatalf("self-approve: %v, want ErrNotCandidate", err)
	}
	if _, _, err := e.catalog.Decide(other, o.Number, true, "ok"); err != nil {
		t.Fatalf("other manager approve: %v", err)
	}
}

// a manager ordering a manager-approved item skips the self-approval — but
// still keeps the paperwork.
func TestSoleManagerAutoSkips(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	form, _ := json.Marshal(map[string]any{"model": "ThinkPad T14", "reason": "I am the manager"})
	o, err := e.catalog.Order(e.as("manager"), OrderInput{
		Reason: "self", Items: []OrderLine{{Item: "New Laptop", FormData: form}}})
	if err != nil {
		t.Fatal(err)
	}
	if o.State != "fulfilled" {
		t.Fatalf("sole manager order should auto-approve and fulfill: %+v", o)
	}
}

func boolp(b bool) *bool { return &b }

// --- request-ticket lifecycle (the leak fix) -----------------------------------
//
// Measured before: the REQ ticket was created in "new", never moved on reject
// or cancel, and a concurrent approve||reject fulfilled an order twice (six
// task tickets for three tasks). Every case below failed against that code.

func TestRejectedOrderClosesRequestTicket(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14", "reason": "budget says no"})
	if err != nil {
		t.Fatal(err)
	}
	if o.RequestTicketID == "" {
		t.Fatal("order created without a request ticket")
	}
	tk, err := e.tickets.Get(e.as("admin"), o.RequestTicketID)
	if err != nil || tk.Status != "awaiting_approval" {
		t.Fatalf("request ticket must wait in awaiting_approval: %v %+v", err, tk)
	}
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, false, "no budget this quarter"); err != nil {
		t.Fatal(err)
	}
	tk, err = e.tickets.Get(e.as("admin"), o.RequestTicketID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != "closed" {
		t.Fatalf("rejected order left %s %s open — the leak", o.Number, tk.Status)
	}
}

func TestApprovedOrderMovesRequestTicketToProgress(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "MacBook Pro 16", "reason": "release build"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, true, "approved"); err != nil {
		t.Fatal(err)
	}
	tk, err := e.tickets.Get(e.as("admin"), o.RequestTicketID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != "in_progress" {
		t.Fatalf("approved order's request ticket should be in_progress, got %s", tk.Status)
	}
}

func TestCancelledOrderClosesRequestTicket(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14", "reason": "changed my mind"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.Cancel(e.as("requester"), o.Number); err != nil {
		t.Fatal(err)
	}
	tk, err := e.tickets.Get(e.as("admin"), o.RequestTicketID)
	if err != nil {
		t.Fatal(err)
	}
	// The requester has no tickets:transition — closure goes through their
	// own Withdraw edge instead (see tickets.Service.Withdraw).
	if tk.Status != "closed" {
		t.Fatalf("requester-cancelled order left %s %s open — the leak", o.Number, tk.Status)
	}
}

type failNthCreateTickets struct {
	Tickets
	failAt int
	calls  int
	err    error
}

func (f *failNthCreateTickets) Create(ctx context.Context, in tickets.CreateInput) (repo.Ticket, error) {
	f.calls++
	if f.calls == f.failAt {
		return repo.Ticket{}, f.err
	}
	return f.Tickets.Create(ctx, in)
}

// Fulfillment runs inside the order transaction. A child-ticket failure must
// abort that transaction, so neither a fulfilled order nor its success event
// survives. The first Create below is the parent REQ; the injected second-call
// failure is the child fulfillment ticket.
func TestFulfillmentChildFailureRollsBack(t *testing.T) {
	e := newEnv(t)
	injected := errors.New("injected child ticket failure")
	failingTickets := &failNthCreateTickets{Tickets: e.tickets, failAt: 2, err: injected}
	e.catalog = New(e.cfg, e.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), failingTickets, e.change)

	if _, err := e.catalog.UpsertItem(e.as("admin"), "Broken Fulfillment", ItemInput{
		ApprovalReq: boolp(false),
		Generates:   "ticket",
	}); err != nil {
		t.Fatal(err)
	}
	_, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "this line cannot open a task",
		Items:  []OrderLine{{Item: "Broken Fulfillment"}},
	})
	if !errors.Is(err, injected) {
		t.Fatalf("order error = %v, want injected child failure", err)
	}
	if failingTickets.calls != 2 {
		t.Fatalf("ticket create calls = %d, want parent then child", failingTickets.calls)
	}

	var fulfilledEvents int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM outbox_events
		WHERE tenant_id = $1 AND event_type = 'catalog.order_fulfilled'`,
		e.tenantID).Scan(&fulfilledEvents); err != nil {
		t.Fatal(err)
	}
	if fulfilledEvents != 0 {
		t.Fatalf("child failure emitted %d catalog.order_fulfilled event(s)", fulfilledEvents)
	}

	var orders int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM catalog_orders WHERE tenant_id = $1`, e.tenantID).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Fatalf("failed fulfillment committed %d order(s)", orders)
	}
}

// Two decisions on one order, fired simultaneously from the same approver.
// Exactly one may act; the loser must face a clean state error — never
// replay the winner's branch. The old code let both through: the double
// fulfill spawned six task tickets for three tasks.
func TestConcurrentOrderDecisionsSingleFulfill(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14", "reason": "race the CAB"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type res struct{ err error }
	approves, rejects := make(chan res, 1), make(chan res, 1)
	go func() {
		<-start
		_, _, err := e.catalog.Decide(e.as("manager"), o.Number, true, "yes")
		approves <- res{err}
	}()
	go func() {
		<-start
		_, _, err := e.catalog.Decide(e.as("manager"), o.Number, false, "no")
		rejects <- res{err}
	}()
	close(start)
	a, r := <-approves, <-rejects
	if (a.err == nil) == (r.err == nil) {
		t.Fatalf("exactly one decision must succeed: approve=%v reject=%v", a.err, r.err)
	}
	if a.err == nil && r.err == nil {
		t.Fatal("both decisions succeeded — the lock is not serializing")
	}
	// Child fulfilment tickets are titled "ORD-x task i/n". Count them.
	var kids int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM tickets WHERE title LIKE $1`, o.Number+" task %").Scan(&kids); err != nil {
		t.Fatal(err)
	}
	if kids > 3 {
		t.Fatalf("double fulfillment: %d task tickets for 3 tasks", kids)
	}
}

// Withdrawing the request ticket does not cancel the order — but the order
// must then refuse approval. Measured before the guard: withdraw the REQ,
// approve the still-pending order, and fulfillment happily spawned task
// tickets for a request its owner had withdrawn. Rejection stays allowed:
// that is the cleanup path for an order whose request is gone.
func TestApproveBlockedAfterRequestWithdrawn(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14", "reason": "changed my mind"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.tickets.Withdraw(e.as("requester"), o.RequestTicketID, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, true, "approve anyway"); !errors.Is(err, ErrState) {
		t.Fatalf("approving an order whose request was withdrawn: %v, want ErrState", err)
	}
	if got, err := e.catalog.Get(e.as("manager"), o.Number); err != nil || got.State != "pending_approval" {
		t.Fatalf("order state after refused approval: %+v (%v)", got, err)
	}
	// reject remains the honest exit
	if _, _, err := e.catalog.Decide(e.as("manager"), o.Number, false, "request was withdrawn"); err != nil {
		t.Fatalf("reject must stay available as cleanup: %v", err)
	}
}

// Child tickets belong to the orderer even when the approving manager runs
// fulfillment from Decide.
func TestFulfilledChildTicketsBelongToRequester(t *testing.T) {
	e := newEnv(t)
	e.seedLaptop(t)
	o, err := e.order(e.as("requester"), map[string]any{"model": "ThinkPad T14", "reason": "new hire"})
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := e.catalog.Decide(e.as("manager"), o.Number, true, ""); err != nil || outcome != "approved" {
		t.Fatalf("decide: %v %s", err, outcome)
	}
	var wrong, children int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE t.requester_id IS DISTINCT FROM $3::uuid), count(*)
		FROM ticket_links l JOIN tickets t ON t.id = l.target_id
		WHERE l.tenant_id = $1 AND l.kind = 'parent_of' AND l.source_id = $2::uuid`,
		e.tenantID, o.RequestTicketID, e.users["requester"]).Scan(&wrong, &children); err != nil {
		t.Fatal(err)
	}
	if children != 3 || wrong != 0 {
		t.Fatalf("children=%d, %d not owned by the requester", children, wrong)
	}
}

// A low-capped standard model still yields a draft change (the change
// service's default risk is moderate, which the cap would refuse).
func TestChangeGeneratingItemLowCapModel(t *testing.T) {
	e := newEnv(t)
	if _, err := e.change.UpsertModel(e.as("admin"), "DNS Record", change.ModelInput{
		RiskCap: "low", ImplPlan: "edit zone", BackoutPlan: "restore zone",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.UpsertItem(e.as("admin"), "DNS Change", ItemInput{
		Generates: "change", GenConfig: json.RawMessage(`{"change_model":"DNS Record"}`),
		ApprovalReq: boolp(false),
	}); err != nil {
		t.Fatal(err)
	}
	o, err := e.catalog.Order(e.as("admin"), OrderInput{
		Reason: "new CNAME", Items: []OrderLine{{Item: "DNS Change"}}})
	if err != nil {
		t.Fatal(err)
	}
	changes, _, err := e.change.Search(e.as("admin"), repo.ChangeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if strings.Contains(c.ShortDesc, o.Number) {
			if c.Risk != "low" || c.Kind != "standard" {
				t.Fatalf("generated change: %+v", c)
			}
			return
		}
	}
	t.Fatalf("no change generated for %s", o.Number)
}

func TestOrderQuantityCap(t *testing.T) {
	e := newEnv(t)
	if _, err := e.catalog.UpsertItem(e.as("admin"), "Pricey", ItemInput{PriceCents: 1 << 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "too many", Items: []OrderLine{{Item: "Pricey", Quantity: 1001}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("quantity over cap: %v, want ErrInvalid", err)
	}
	if _, err := e.catalog.Order(e.as("requester"), OrderInput{
		Reason: "overflow", Items: []OrderLine{{Item: "Pricey", Quantity: 1000}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cost overflow: %v, want ErrInvalid", err)
	}
}
