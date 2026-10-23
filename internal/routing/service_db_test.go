package routing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// env is one isolated tenant plus the routing service and a tickets service wired
// to it, so tests exercise the real create→route path. Same shape as the ticket
// suite: every test gets its own tenant, parallel-safe by construction.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	routing  *Service
	tickets  *tickets.Service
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'RTG') RETURNING id`,
		"rt"+suffix, "Route "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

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
			t.Fatalf("create membership: %v", err)
		}
		e.users[role] = id
	}
	// two extra agents so round-robin and least-loaded have choices
	e.users["agent2"] = e.mustUser("agent2-" + suffix)
	e.users["agent3"] = e.mustUser("agent3-" + suffix)

	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	e.routing = New(cfg, pool, logger)
	e.tickets = tickets.New(cfg, pool, logger)
	e.tickets.SetRouter(e.routing)
	return e
}

func (e *env) mustUser(email string) string {
	var id string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
		email, "Extra Agent").Scan(&id); err != nil {
		e.t.Fatalf("create extra user: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'agent')`, e.tenantID, id); err != nil {
		e.t.Fatalf("create extra membership: %v", err)
	}
	return id
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	return e.asUser(e.users[role], role)
}

func (e *env) asUser(id, role string) context.Context {
	actor := tenant.Actor{
		UserID: id, TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test",
	}
	ctx := tenant.WithActor(context.Background(), actor)
	return authz.WithGrant(ctx, authz.GrantFor(actor, nil))
}

func jsonRaw(s string) json.RawMessage { return json.RawMessage(s) }

func TestGroupQueueRuleCRUD(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	g, err := e.routing.UpsertGroup(ctx, "Help Desk", GroupInput{
		Description: "front line", Strategy: "least_loaded",
		Members: []MemberSpec{{UserID: e.users["agent"], Role: "lead"}, {UserID: e.users["agent2"]}},
	})
	if err != nil {
		t.Fatalf("upsert group: %v", err)
	}
	if g.MemberCount != 2 || g.LeadName != "agent user" {
		t.Fatalf("group: members=%d lead=%q", g.MemberCount, g.LeadName)
	}
	if len(g.Members) != 2 || g.Members[0].MemberRole != "lead" {
		t.Fatalf("members: %+v", g.Members)
	}

	// Replacing members is a full swap, and unknown users must fail loudly.
	if _, err := e.routing.ReplaceMembers(ctx, "Help Desk",
		[]MemberSpec{{UserID: e.users["agent2"], Role: "lead"}}); err != nil {
		t.Fatalf("replace members: %v", err)
	}
	if g, err = e.routing.GetGroup(ctx, "help desk"); err != nil || g.MemberCount != 1 {
		t.Fatalf("after replace: %+v %v", g, err)
	}
	if _, err := e.routing.ReplaceMembers(ctx, "Help Desk",
		[]MemberSpec{{UserID: uuid.NewString()}}); err == nil {
		t.Fatal("unknown member must be rejected")
	}

	q, err := e.routing.UpsertQueue(ctx, "help-desk", QueueInput{Description: "qd", Group: "Help Desk", Sort: 5})
	if err != nil {
		t.Fatalf("upsert queue: %v", err)
	}
	if q.GroupName != "Help Desk" || q.Sort != 5 {
		t.Fatalf("queue: %+v", q)
	}
	list, err := e.routing.ListQueues(ctx)
	if err != nil || len(list) != 1 || list[0].OpenCount != 0 {
		t.Fatalf("list queues: %+v %v", list, err)
	}

	rule, err := e.routing.UpsertRule(ctx, "net-rule", RuleInput{
		Sort:       10,
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"network"}]`),
		Actions:    Actions{Queue: "help-desk", Group: "Help Desk", Assign: "least_loaded"},
	})
	if err != nil {
		t.Fatalf("upsert rule: %v", err)
	}
	if rule.StopOnMatch != true {
		t.Fatal("rules default to stop_on_match")
	}
	// invalid rulebook entries are rejected at the API, not silently stored
	if _, err := e.routing.UpsertRule(ctx, "bad", RuleInput{Actions: Actions{Assign: "astrology"}}); err == nil {
		t.Fatal("bad assign must fail")
	}
	if _, err := e.routing.UpsertRule(ctx, "bad2", RuleInput{
		Conditions: jsonRaw(`[{"field":"x","op":"sounds_nice"}]`), Actions: Actions{}}); err == nil {
		t.Fatal("bad condition op must fail")
	}
	if err := e.routing.DeleteRule(ctx, rule.ID); err != nil {
		t.Fatalf("delete rule: %v", err)
	}
	if err := e.routing.DeleteQueue(ctx, q.ID); err != nil {
		t.Fatalf("delete queue: %v", err)
	}
}

func TestRoutingAuthz(t *testing.T) {
	e := newEnv(t)

	// requester: no routing visibility at all
	if _, err := e.routing.ListGroups(e.as("requester")); err == nil || !isDenied(err) {
		t.Fatalf("requester list groups: %v", err)
	}
	// agent: may read, may not manage
	if _, err := e.routing.ListGroups(e.as("agent")); err != nil {
		t.Fatalf("agent list groups: %v", err)
	}
	if _, err := e.routing.UpsertGroup(e.as("agent"), "Nope", GroupInput{}); err == nil || !isDenied(err) {
		t.Fatalf("agent upsert group: %v", err)
	}
	// manager: full routing control
	if _, err := e.routing.UpsertQueue(e.as("manager"), "mgr-queue", QueueInput{}); err != nil {
		t.Fatalf("manager upsert queue: %v", err)
	}
}

func isDenied(err error) bool {
	var d authz.ErrDenied
	return errors.As(err, &d)
}

func TestRoundRobinOnCreate(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	if _, err := e.routing.UpsertGroup(ctx, "Network Team", GroupInput{
		Strategy: "round_robin",
		Members:  []MemberSpec{{UserID: e.users["agent"]}, {UserID: e.users["agent2"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertQueue(ctx, "network-team", QueueInput{Group: "Network Team"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "net", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"network"}]`),
		Actions:    Actions{Queue: "network-team", Group: "Network Team", Assign: "round_robin"},
	}); err != nil {
		t.Fatal(err)
	}

	agentCtx := e.as("agent") // agents create on behalf of requesters all the time
	seen := map[string]int{}
	for _, title := range []string{"VPN down", "Switch flapping", "DNS slow"} {
		tkt, err := e.tickets.Create(agentCtx, tickets.CreateInput{
			Type: "incident", Title: title, RequesterID: e.users["requester"], Category: "network",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if tkt.QueueName != "network-team" || tkt.GroupName != "Network Team" {
			t.Fatalf("ticket %s not routed: queue=%q group=%q", tkt.Number, tkt.QueueName, tkt.GroupName)
		}
		if tkt.AssigneeID == nil || *tkt.AssigneeID == "" {
			t.Fatal("round_robin left the ticket unassigned")
		}
		seen[*tkt.AssigneeID]++
	}
	// three tickets, two people: someone takes two, nobody is skipped forever
	if len(seen) != 2 {
		t.Fatalf("round-robin spread across %d people, want 2: %+v", len(seen), seen)
	}
	// and the alternation is real: consecutive tickets differ
	var numbers []string
	page, err := e.tickets.Search(ctx, repo.TicketFilter{TenantID: e.tenantID, Sort: "number"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range page.Items {
		numbers = append(numbers, *it.AssigneeID)
	}
	if len(numbers) != 3 || (numbers[0] == numbers[1] && numbers[1] == numbers[2]) {
		t.Fatalf("expected alternation, got %v", numbers)
	}
}

func TestLeastLoadedAndLead(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	// group A: lead only (rule assign=lead). group B: two members, least_loaded.
	if _, err := e.routing.UpsertGroup(ctx, "Leads R Us", GroupInput{
		Members: []MemberSpec{{UserID: e.users["agent"], Role: "lead"}, {UserID: e.users["agent2"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertQueue(ctx, "lead-q", QueueInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "critical-to-lead", RuleInput{
		Sort:       10,
		Conditions: jsonRaw(`[{"field":"type","op":"eq","value":"incident"},{"field":"priority","op":"in","value":["critical"]}]`),
		Actions:    Actions{Queue: "lead-q", Group: "Leads R Us", Assign: "lead"},
	}); err != nil {
		t.Fatal(err)
	}
	// A rule that matches the same ticket later must never run: if the lead rule's
	// stop_on_match regressed, the category below would be stamped on.
	if _, err := e.routing.UpsertRule(ctx, "shadow", RuleInput{
		Sort:       20,
		Conditions: jsonRaw(`[{"field":"priority","op":"eq","value":"critical"}]`),
		Actions:    Actions{Category: "overwritten?"},
	}); err != nil {
		t.Fatal(err)
	}

	impact, urgency := "critical", "critical"
	tkt, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Datacenter on fire", Impact: impact, Urgency: urgency,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkt.AssigneeID == nil || *tkt.AssigneeID != e.users["agent"] {
		t.Fatalf("critical must land on the lead: %v", derefStr(tkt.AssigneeID))
	}
	if tkt.QueueName != "lead-q" || tkt.Category == "overwritten?" {
		t.Fatalf("stop_on_match violated: %+v", tkt)
	}

	// least_loaded: bury agent in open work by hand, then route → picks agent2.
	if _, err := e.routing.UpsertGroup(ctx, "Busy Bees", GroupInput{
		Strategy: "least_loaded",
		Members:  []MemberSpec{{UserID: e.users["agent"]}, {UserID: e.users["agent2"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertQueue(ctx, "bees-q", QueueInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "bees", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"database"}]`),
		Actions:    Actions{Queue: "bees-q", Group: "Busy Bees", Assign: "group_strategy"},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
			Type: "incident", Title: "Existing pile " + string(rune('a'+i)), AssigneeID: e.users["agent"],
		}); err != nil {
			t.Fatal(err)
		}
	}
	tkt, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Query slow", Category: "database",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkt.AssigneeID == nil || *tkt.AssigneeID != e.users["agent2"] {
		t.Fatalf("least_loaded must pick the free agent: %v", derefStr(tkt.AssigneeID))
	}
}

func TestOnCallStrategy(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	onCall, _ := json.Marshal(OnCall{
		Users: []string{e.users["agent3"], e.users["agent"]}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if _, err := e.routing.UpsertGroup(ctx, "Night Watch", GroupInput{
		Strategy: "on_call", OnCall: onCall,
		Members: []MemberSpec{{UserID: e.users["agent"]}, {UserID: e.users["agent3"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertQueue(ctx, "night-q", QueueInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "night", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"security"}]`),
		Actions:    Actions{Queue: "night-q", Group: "Night Watch", Assign: "group_strategy"},
	}); err != nil {
		t.Fatal(err)
	}
	// weekly steps from 2020-01-06: whoever's week it is, it must be a member
	tkt, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Phishing blast", Category: "security",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := derefStr(tkt.AssigneeID)
	if got != e.users["agent"] && got != e.users["agent3"] {
		t.Fatalf("on_call picked a non-member: %v", got)
	}
	// Day 14: a covering shift outranks the rotation arithmetic — the human
	// who put it on the calendar wins over the formula. agent2 is NOT in the
	// rotation, so the only way it gets the ticket is through the shift.
	nw, err := e.routing.GetGroup(ctx, "Night Watch")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := repo.NewOncall(e.pool).InsertOncall(context.Background(), e.tenantID,
		nw.ID, e.users["agent2"], now.Add(-time.Hour), now.Add(time.Hour), "schedule", "relief", ""); err != nil {
		t.Fatal(err)
	}
	tkt, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Phishing blast two", Category: "security",
	})
	if err != nil {
		t.Fatal(err)
	}
	if derefStr(tkt.AssigneeID) != e.users["agent2"] {
		t.Fatalf("on-call shift must beat the rotation, got %v", derefStr(tkt.AssigneeID))
	}
}

func TestQueueAndInboxFilters(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.routing.UpsertGroup(ctx, "Desk", GroupInput{
		Members: []MemberSpec{{UserID: e.users["agent"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertQueue(ctx, "desk-q", QueueInput{Group: "Desk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "desk", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"network"}]`),
		Actions:    Actions{Queue: "desk-q", Group: "Desk", Assign: "round_robin"},
	}); err != nil {
		t.Fatal(err)
	}

	routed, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Routed ticket", Category: "network",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Plain ticket",
	})
	if err != nil {
		t.Fatal(err)
	}

	// queue filter: exactly the routed one
	page, err := e.tickets.Search(ctx, repo.TicketFilter{TenantID: e.tenantID, Queue: "desk-q"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != routed.ID {
		t.Fatalf("queue filter: %+v", page.Items)
	}
	// group filter by name works too
	page, err = e.tickets.Search(ctx, repo.TicketFilter{TenantID: e.tenantID, Group: "Desk"})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("group filter: %d %v", len(page.Items), err)
	}
	// inbox: agent (group member) sees the routed one, not the plain one;
	// requester with OwnOnly sees their own tickets only regardless of inbox flag.
	f, err := tickets.ParseFilter(tickets.FilterParams{
		Raw: mustQuery("inbox=true&open=true"), ViewerID: e.users["agent"],
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err = e.tickets.Search(e.as("agent"), f)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != routed.ID {
		t.Fatalf("agent inbox: %+v", page.Items)
	}
	// queues_list open counts picked up the routed ticket
	queues, err := e.routing.ListQueues(ctx)
	if err != nil || len(queues) != 1 || queues[0].OpenCount != 1 {
		t.Fatalf("queue open counts: %+v %v", queues, err)
	}
}

// A later rule must be able to assign inside the group an earlier rule already
// set, and must not move the ticket onto a different group.
func TestLaterRuleAssignsWithinEarlierGroup(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	onCall, err := json.Marshal(OnCall{
		Users: []string{e.users["agent2"]}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertGroup(ctx, "Follow Up", GroupInput{
		Strategy: "on_call", OnCall: onCall,
		Members: []MemberSpec{{UserID: e.users["agent2"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertGroup(ctx, "Other Desk", GroupInput{
		Strategy: "round_robin",
		Members:  []MemberSpec{{UserID: e.users["agent3"]}},
	}); err != nil {
		t.Fatal(err)
	}
	stop := false
	if _, err := e.routing.UpsertRule(ctx, "set-group", RuleInput{
		Sort: 10, StopOnMatch: &stop,
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"followup"}]`),
		Actions:    Actions{Group: "Follow Up", Assign: "keep"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "assign-oncall", RuleInput{
		Sort: 20, StopOnMatch: &stop,
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"followup"}]`),
		Actions:    Actions{Group: "Follow Up", Assign: "on_call"},
	}); err != nil {
		t.Fatal(err)
	}
	tkt, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Needs an owner", Category: "followup",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkt.GroupName != "Follow Up" {
		t.Fatalf("group: %q", tkt.GroupName)
	}
	if derefStr(tkt.AssigneeID) != e.users["agent2"] {
		t.Fatalf("later on_call rule must assign inside the earlier group, got %q", derefStr(tkt.AssigneeID))
	}

	// A later rule that names a different group still assigns inside the first.
	if _, err := e.routing.UpsertRule(ctx, "handoff-group", RuleInput{
		Sort: 30, StopOnMatch: &stop,
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"handoff"}]`),
		Actions:    Actions{Group: "Follow Up", Assign: "keep"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "handoff-assign", RuleInput{
		Sort: 40, StopOnMatch: &stop,
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"handoff"}]`),
		Actions:    Actions{Group: "Other Desk", Assign: "round_robin"},
	}); err != nil {
		t.Fatal(err)
	}
	tkt, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Stay with the first group", Category: "handoff",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tkt.GroupName != "Follow Up" {
		t.Fatalf("first group must win, got %q", tkt.GroupName)
	}
	if derefStr(tkt.AssigneeID) != e.users["agent2"] {
		t.Fatalf("assignment must use the group already chosen, got %q", derefStr(tkt.AssigneeID))
	}
}

func TestOnCallRejectsForeignUsers(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	outsider := e.outsider()

	good, err := json.Marshal(OnCall{
		Users: []string{e.users["agent"]}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertGroup(ctx, "Watch", GroupInput{
		Strategy: "on_call", OnCall: good,
		Members: []MemberSpec{{UserID: e.users["agent"]}},
	}); err != nil {
		t.Fatal(err)
	}

	bad, err := json.Marshal(OnCall{
		Users: []string{outsider}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertGroup(ctx, "Watch", GroupInput{Strategy: "on_call", OnCall: bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign on_call user: %v, want ErrInvalid", err)
	}
	g, err := e.routing.GetGroup(ctx, "Watch")
	if err != nil {
		t.Fatal(err)
	}
	var stored OnCall
	if err := json.Unmarshal(g.OnCall, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Users) != 1 || stored.Users[0] != e.users["agent"] {
		t.Fatalf("foreign id must not be stored, on_call=%s", g.OnCall)
	}

	if _, err := e.routing.ReplaceMembers(ctx, "Watch", []MemberSpec{{UserID: outsider}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign member: %v, want ErrInvalid", err)
	}
	if _, err := e.routing.UpsertGroup(ctx, "Watch", GroupInput{
		Strategy: "on_call", OnCall: good,
		Members: []MemberSpec{{UserID: outsider, Role: "lead"}},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign member on upsert: %v, want ErrInvalid", err)
	}
	g, err = e.routing.GetGroup(ctx, "Watch")
	if err != nil || g.MemberCount != 1 {
		t.Fatalf("roster must be unchanged: count=%d err=%v", g.MemberCount, err)
	}
}

func TestOnCallSkipsStoredForeignUser(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	outsider := e.outsider()
	good, err := json.Marshal(OnCall{
		Users: []string{e.users["agent"]}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.routing.UpsertGroup(ctx, "Watch", GroupInput{Strategy: "on_call", OnCall: good})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "watch", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"pager"}]`),
		Actions:    Actions{Group: "Watch", Assign: "on_call"},
	}); err != nil {
		t.Fatal(err)
	}

	poison, err := json.Marshal(OnCall{
		Users: []string{outsider}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE groups SET on_call = $1::jsonb WHERE id = $2`, poison, g.ID); err != nil {
		t.Fatal(err)
	}
	tkt, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Page the outsider", Category: "pager",
	})
	if err != nil {
		t.Fatalf("create must skip a foreign rotation user, not fail: %v", err)
	}
	if derefStr(tkt.AssigneeID) != "" {
		t.Fatalf("foreign rotation user was assigned: %s", derefStr(tkt.AssigneeID))
	}
	if tkt.GroupName != "Watch" {
		t.Fatalf("group should still be set: %q", tkt.GroupName)
	}

	if _, err := e.pool.Exec(context.Background(),
		`UPDATE groups SET on_call = $1::jsonb WHERE id = $2`,
		[]byte(`{"users":["not-a-uuid"],"rotate":"weekly","anchor":"2020-01-06"}`), g.ID); err != nil {
		t.Fatal(err)
	}
	tkt, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Page the garbage id", Category: "pager",
	})
	if err != nil {
		t.Fatalf("create must skip a garbage rotation id, not fail: %v", err)
	}
	if derefStr(tkt.AssigneeID) != "" {
		t.Fatalf("garbage rotation id was assigned: %s", derefStr(tkt.AssigneeID))
	}

	// A covering shift for the outsider is not an assignee; the valid rotation is.
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE groups SET on_call = $1::jsonb WHERE id = $2`, good, g.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := repo.NewOncall(e.pool).InsertOncall(context.Background(), e.tenantID,
		g.ID, outsider, now.Add(-time.Hour), now.Add(time.Hour), "override", "foreign relief", ""); err != nil {
		t.Fatal(err)
	}
	tkt, err = e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Page the real rotation", Category: "pager",
	})
	if err != nil {
		t.Fatal(err)
	}
	if derefStr(tkt.AssigneeID) != e.users["agent"] {
		t.Fatalf("foreign shift must fall through to the rotation, got %q", derefStr(tkt.AssigneeID))
	}
}

// outsider is an active user who belongs to a different tenant.
func (e *env) outsider() string {
	e.t.Helper()
	ctx := context.Background()
	suffix := uuid.NewString()[:10]
	var otherTenant, id string
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'OTH') RETURNING id`,
		"ot"+suffix, "Other "+suffix).Scan(&otherTenant); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, otherTenant)
	})
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
		"outsider-"+suffix+"@example.test", "Outsider").Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'agent')`, otherTenant, id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func mustQuery(s string) url.Values {
	v, err := url.ParseQuery(s)
	if err != nil {
		panic(s)
	}
	return v
}

// Same junk-id family: queues and rules must answer not-found, never the
// driver's uuid-cast failure.
func TestJunkIDDeletesAreNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	for _, id := range []string{"no-such", "01a135ee-0000-7000-8000-000000000000"} {
		if err := e.routing.DeleteQueue(ctx, id); !errors.Is(err, repo.ErrQueueNotFound) {
			t.Fatalf("DeleteQueue(%q): %v, want ErrQueueNotFound", id, err)
		}
		if err := e.routing.DeleteRule(ctx, id); !errors.Is(err, repo.ErrRuleNotFound) {
			t.Fatalf("DeleteRule(%q): %v, want ErrRuleNotFound", id, err)
		}
	}
}

func TestAutomationsSimulateExplainAndRestrictedQueues(t *testing.T) {
	e := newEnv(t)
	adminCtx := e.as("admin")
	agentCtx := e.as("agent")
	agent2Ctx := e.asUser(e.users["agent2"], "agent")

	// 1. Create an HR restricted queue owned by HR group (only agent is a member, not agent2).
	if _, err := e.routing.UpsertGroup(adminCtx, "HR Confidential", GroupInput{
		Strategy: "round_robin",
		Members:  []MemberSpec{{UserID: e.users["agent"], Role: "lead"}},
	}); err != nil {
		t.Fatal(err)
	}
	restrictedTrue := true
	if _, err := e.routing.UpsertQueue(adminCtx, "hr-sensitive", QueueInput{
		Group:      "HR Confidential",
		Restricted: &restrictedTrue,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(adminCtx, "route-hr-payroll", RuleInput{
		Sort:       10,
		Conditions: jsonRaw(`[{"field":"title","op":"contains","value":"payroll"}]`),
		Actions:    Actions{Queue: "hr-sensitive", Group: "HR Confidential", Assign: "lead"},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Dry-run simulator verifies the rule matches without mutating state.
	sim, err := e.routing.SimulateRouting(adminCtx, SimulateInput{
		Type:  "incident",
		Title: "Urgent payroll discrepancy",
	})
	if err != nil {
		t.Fatalf("SimulateRouting: %v", err)
	}
	if sim.Queue != "hr-sensitive" || sim.Group != "HR Confidential" {
		t.Fatalf("expected simulator to route to hr-sensitive / HR Confidential, got %+v", sim)
	}

	// 3. Create a post-create automation rule that adds tag "vip-escalated" when priority=critical.
	if _, err := e.routing.UpsertAutomation(adminCtx, AutomationInput{
		Name:       "auto-tag-critical",
		Trigger:    "ticket_updated",
		Conditions: jsonRaw(`[{"field":"priority","op":"eq","value":"critical"}]`),
		Actions:    Actions{AddTags: []string{"vip-escalated"}},
	}); err != nil {
		t.Fatalf("UpsertAutomation: %v", err)
	}

	// 4. Create the ticket; verify routing and explainability trace.
	tkt, err := e.tickets.Create(agentCtx, tickets.CreateInput{
		Type:  "incident",
		Title: "Payroll Direct Deposit Missing",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if tkt.QueueName != "hr-sensitive" {
		t.Fatalf("expected queue hr-sensitive, got %q", tkt.QueueName)
	}

	// 5. Verify restricted queue hides the ticket from agent2 (who is not in HR Confidential),
	// while agent (group member) and admin (routing:manage) can see it.
	pAgent2, err := e.tickets.Search(agent2Ctx, repo.TicketFilter{Text: "Payroll"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pAgent2.Items) != 0 {
		t.Fatalf("restricted queue leaked ticket to non-member agent2: %+v", pAgent2.Items)
	}
	if _, err := e.tickets.Get(agent2Ctx, tkt.Number); !errors.Is(err, tickets.ErrNotFound) {
		t.Fatalf("restricted direct get leaked ticket: %v", err)
	}
	if _, err := e.routing.ExplainTicket(agent2Ctx, tkt.Number); !errors.Is(err, tickets.ErrNotFound) {
		t.Fatalf("restricted explain leaked ticket: %v", err)
	}
	ordinary, err := e.tickets.Create(agent2Ctx, tickets.CreateInput{
		Type: "incident", Title: "Ordinary visible merge target",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.tickets.Merge(agent2Ctx, tkt.Number, ordinary.Number, "should not see source"); !errors.Is(err, tickets.ErrNotFound) {
		t.Fatalf("restricted merge lookup leaked ticket: %v", err)
	}
	if err := repo.NewTickets(e.pool).WatchTicket(context.Background(), e.tenantID, tkt.ID, e.users["agent2"]); err != nil {
		t.Fatal(err)
	}
	if _, err := e.tickets.Get(agent2Ctx, tkt.Number); !errors.Is(err, tickets.ErrNotFound) {
		t.Fatalf("restricted queue watcher bypassed restricted queue: %v", err)
	}
	pAgent, err := e.tickets.Search(agentCtx, repo.TicketFilter{Text: "Payroll"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pAgent.Items) != 1 {
		t.Fatalf("group member agent should see restricted queue ticket, got %d", len(pAgent.Items))
	}
	nonMember := e.users["agent2"]
	if _, err := e.tickets.Update(adminCtx, tkt.Number, tickets.UpdateInput{AssigneeID: &nonMember}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.tickets.Get(agent2Ctx, tkt.Number); !errors.Is(err, tickets.ErrNotFound) {
		t.Fatalf("assignee participation bypassed restricted queue: %v", err)
	}
	myQueue, err := e.tickets.MyQueue(agent2Ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, bucket := range [][]repo.Ticket{myQueue.Assigned, myQueue.Requested, myQueue.Unassigned} {
		for _, queued := range bucket {
			if queued.ID == tkt.ID {
				t.Fatal("restricted ticket leaked through MyQueue")
			}
		}
	}

	// 6. Escalate ticket priority to critical -> triggers post-create automation rule.
	crit := "critical"
	updated, err := e.tickets.Update(agentCtx, tkt.Number, tickets.UpdateInput{Priority: &crit})
	if err != nil {
		t.Fatalf("Update priority: %v", err)
	}
	hasTag := false
	for _, tg := range updated.Tags {
		if tg == "vip-escalated" {
			hasTag = true
		}
	}
	if !hasTag {
		t.Fatalf("expected automation to stamp vip-escalated tag, got %v", updated.Tags)
	}
	version := updated.Version
	updated, err = e.routing.ApplyOnUpdate(agentCtx, updated, "ticket_updated")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != version {
		t.Fatalf("already-present automation tag bumped version %d -> %d", version, updated.Version)
	}

	// 7. ExplainTicket returns both the routing and automation execution traces.
	exp, err := e.routing.ExplainTicket(agentCtx, tkt.Number)
	if err != nil {
		t.Fatalf("ExplainTicket: %v", err)
	}
	if len(exp.Executions) < 2 {
		t.Fatalf("expected at least 2 rule executions (routing + automation), got %d", len(exp.Executions))
	}
}

func TestSimulatorPredictsRoundRobinAndScheduledOnCall(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.routing.UpsertGroup(ctx, "Simulation RR", GroupInput{
		Strategy: "round_robin",
		Members:  []MemberSpec{{UserID: e.users["agent"]}, {UserID: e.users["agent2"]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "simulation-rr", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"simulation-rr"}]`),
		Actions:    Actions{Group: "Simulation RR", Assign: "round_robin"},
	}); err != nil {
		t.Fatal(err)
	}
	sim, err := e.routing.SimulateRouting(ctx, SimulateInput{
		Type: "incident", Title: "Predict round robin", Category: "simulation-rr",
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Apply round robin", Category: "simulation-rr",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sim.AssigneeID == "" || sim.AssigneeID != derefStr(created.AssigneeID) {
		t.Fatalf("round-robin simulation=%q actual=%q", sim.AssigneeID, derefStr(created.AssigneeID))
	}

	rotation, _ := json.Marshal(OnCall{
		Users: []string{e.users["agent"]}, Rotate: "weekly", Anchor: "2020-01-06",
	})
	group, err := e.routing.UpsertGroup(ctx, "Simulation OnCall", GroupInput{
		Strategy: "on_call", OnCall: rotation,
		Members: []MemberSpec{{UserID: e.users["agent"]}, {UserID: e.users["agent2"]}},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := repo.NewOncall(e.pool).InsertOncall(context.Background(), e.tenantID,
		group.ID, e.users["agent2"], now.Add(-time.Hour), now.Add(time.Hour), "override", "simulation", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.routing.UpsertRule(ctx, "simulation-oncall", RuleInput{
		Conditions: jsonRaw(`[{"field":"category","op":"eq","value":"simulation-oncall"}]`),
		Actions:    Actions{Group: "Simulation OnCall", Assign: "on_call"},
	}); err != nil {
		t.Fatal(err)
	}
	onCall, err := e.routing.SimulateRouting(ctx, SimulateInput{
		Type: "incident", Title: "Predict on-call", Category: "simulation-oncall",
	})
	if err != nil {
		t.Fatal(err)
	}
	if onCall.AssigneeID != e.users["agent2"] {
		t.Fatalf("on-call simulator ignored scheduled shift: got %q", onCall.AssigneeID)
	}
}

func TestRuleWritersRejectMalformedConditions(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.routing.UpsertRule(ctx, "bad-routing-json", RuleInput{
		Conditions: json.RawMessage(`{oops`),
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("routing conditions: %v, want ErrInvalid", err)
	}
	if _, err := e.routing.UpsertAutomation(ctx, AutomationInput{
		Name: "bad-automation-json", Conditions: json.RawMessage(`{oops`),
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("automation conditions: %v, want ErrInvalid", err)
	}
}
