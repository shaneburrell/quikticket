package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/storage"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// env is one isolated tenant with the shipped workflow and three users. Every test gets
// its own tenant so parallel runs cannot see each other's tickets.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tenantID string
	users    map[string]string // role → user id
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
	slug := "tt" + suffix
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'TST') RETURNING id`,
		slug, "Test "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	e := &env{t: t, pool: pool, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "agent", "requester", "readonly"} {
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

	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	svc := New(cfg, pool, logger)
	svc.WithStorage(mustStorage(t, cfg.Storage.Dir))
	e.svc = svc
	return e
}

func mustStorage(t *testing.T, dir string) storage.Driver {
	t.Helper()
	d, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// as returns a context carrying the given role's identity, exactly as the auth middleware
// would: actor plus resolved grant.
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

func (e *env) create(ctx context.Context, in CreateInput) repo.Ticket {
	e.t.Helper()
	if in.Type == "" {
		in.Type = "incident"
	}
	if in.Title == "" {
		in.Title = "Test ticket " + uuid.NewString()[:8]
	}
	tkt, err := e.svc.Create(ctx, in)
	if err != nil {
		e.t.Fatalf("create: %v", err)
	}
	return tkt
}

func TestCreateDerivesPriorityFromTheMatrix(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	cases := []struct{ impact, urgency, want string }{
		{"critical", "critical", "critical"},
		{"high", "low", "medium"},
		{"low", "low", "low"},
	}
	for _, c := range cases {
		tkt, err := e.svc.Create(ctx, CreateInput{
			Type: "incident", Title: "priority " + c.impact + "/" + c.urgency,
			Impact: c.impact, Urgency: c.urgency,
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if tkt.Priority != c.want {
			t.Errorf("impact %s urgency %s → priority %s, want %s", c.impact, c.urgency, tkt.Priority, c.want)
		}
	}

	// An explicit priority wins, and an unknown one is refused rather than guessed.
	explicit, err := e.svc.Create(ctx, CreateInput{
		Type: "incident", Title: "explicit priority", Impact: "low", Urgency: "low", Priority: "critical",
	})
	if err != nil || explicit.Priority != "critical" {
		t.Errorf("explicit priority ignored: %+v %v", explicit, err)
	}
	if _, err := e.svc.Create(ctx, CreateInput{Type: "incident", Title: "bad priority", Priority: "urgent"}); err == nil {
		t.Error("an unknown priority should be rejected")
	}
}

func TestCreateRejectsUnknownTicketTypeAndStatus(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	if _, err := e.svc.Create(ctx, CreateInput{Type: "incidentt", Title: "typo in type"}); err == nil {
		t.Error("unknown type should fail")
	}
	if _, err := e.svc.Create(ctx, CreateInput{Type: "incident", Title: "wrong status", Status: "done"}); err == nil {
		t.Error("status outside the type's workflow should fail")
	}
}

func TestCreateEnforcesCustomFieldDefinitions(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	// A key nobody defined, while the tenant does define fields.
	if _, err := e.svc.Create(ctx, CreateInput{
		Type: "incident", Title: "unknown custom key", Custom: map[string]any{"nope": 1},
	}); err == nil {
		t.Error("unknown custom field should be rejected once fields are defined")
	}
	// A select with a value off its list.
	if _, err := e.svc.Create(ctx, CreateInput{
		Type: "incident", Title: "bad option", Custom: map[string]any{"site": "mars"},
	}); err == nil {
		t.Error("option off the list should be rejected")
	}
	// The human label is accepted and stored as the canonical value.
	tkt, err := e.svc.Create(ctx, CreateInput{
		Type: "incident", Title: "label accepted", Custom: map[string]any{"site": "EMEA"},
	})
	if err != nil {
		t.Fatalf("create by label: %v", err)
	}
	var custom map[string]any
	if err := json.Unmarshal(tkt.CustomFields, &custom); err != nil {
		t.Fatal(err)
	}
	if custom["site"] != "emea" {
		t.Errorf("expected the stored value to be normalised, got %v", custom["site"])
	}
	// A date field coerces a plain date.
	req, err := e.svc.Create(ctx, CreateInput{
		Type: "service_request", Title: "dated request", Custom: map[string]any{"requested_for": "2026-11-01"},
	})
	if err != nil {
		t.Fatalf("date field: %v", err)
	}
	if err := json.Unmarshal(req.CustomFields, &custom); err != nil {
		t.Fatal(err)
	}
	if custom["requested_for"] != "2026-11-01" {
		t.Errorf("date not normalised: %v", custom["requested_for"])
	}
}

func TestRequesterSeesOnlyTheirOwnTickets(t *testing.T) {
	e := newEnv(t)
	agentCtx := e.as("agent")
	requesterCtx := e.as("requester")

	mine := e.create(requesterCtx, CreateInput{Title: "my own problem"})
	theirs := e.create(agentCtx, CreateInput{Title: "somebody else's business"})

	if _, err := e.svc.Get(requesterCtx, mine.ID); err != nil {
		t.Errorf("requester should read their own ticket: %v", err)
	}
	if _, err := e.svc.Get(requesterCtx, theirs.ID); err == nil {
		t.Error("requester must not read a stranger's ticket")
	} else if !errors.Is(err, ErrNotFound) {
		t.Errorf("the denial should look like a missing ticket, got %v", err)
	}

	page, err := e.svc.Search(requesterCtx, repo.TicketFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.RequesterID == nil || *item.RequesterID != e.users["requester"] {
			t.Errorf("search leaked %s to a requester", item.Number)
		}
	}

	// Staff see both.
	all, err := e.svc.Search(agentCtx, repo.TicketFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Items) < 2 {
		t.Errorf("agent should see the whole queue, got %d", len(all.Items))
	}
}

func TestRequesterCannotAssignOrTakeInternalNotes(t *testing.T) {
	e := newEnv(t)
	agentCtx := e.as("agent")
	requesterCtx := e.as("requester")

	tkt := e.create(agentCtx, CreateInput{Title: "assignment guard"})
	own := e.create(requesterCtx, CreateInput{Title: "requester's own ticket"})

	if _, err := e.svc.Update(requesterCtx, tkt.ID, UpdateInput{AssigneeID: strp(e.users["agent"])}); err == nil {
		t.Error("a requester must not assign tickets")
	}
	if _, err := e.svc.Update(agentCtx, tkt.ID, UpdateInput{AssigneeID: strp(e.users["agent"])}); err != nil {
		t.Errorf("agents may assign: %v", err)
	}
	if _, err := e.svc.AddComment(requesterCtx, own.ID, "private thought", "internal", "comment"); err == nil {
		t.Error("work notes are staff-only")
	}
	if _, err := e.svc.AddComment(requesterCtx, own.ID, "public reply", "public", "comment"); err != nil {
		t.Errorf("requesters may reply on their own ticket: %v", err)
	}
}

func TestTransitionGuardsAreEnforcedAndReportingIsUseful(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	tkt := e.create(ctx, CreateInput{Title: "will be resolved", Impact: "high", Urgency: "high"})

	// new → resolved is not an allowed move at all.
	if _, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "resolved"}); err == nil {
		t.Fatal("skipping in_progress must not be possible")
	} else if !errors.Is(err, ErrTransition) {
		t.Errorf("want ErrTransition, got %v", err)
	}

	if _, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "in_progress"}); err != nil {
		t.Fatalf("start work: %v", err)
	}

	// Resolve demands an assignee, a resolution code and a comment.
	available, err := e.svc.Transitions(ctx, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	var resolve *TransitionView
	for i := range available {
		if available[i].To == "resolved" {
			resolve = &available[i]
		}
	}
	if resolve == nil {
		t.Fatal("resolved should be reachable from in_progress")
	}
	if resolve.Allowed {
		t.Errorf("resolve should be blocked before its fields are filled: %+v", resolve)
	}
	if len(resolve.Missing) == 0 {
		t.Errorf("the view should name what is missing: %+v", resolve)
	}

	if _, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "resolved", Comment: "done"}); err == nil {
		t.Error("resolve without assignee/resolution code must fail")
	}

	// One call: supply the guards and move in the same breath.
	out, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{
		To:      "resolved",
		Comment: "Restarted the agent, watcher came back clean",
		Fields: map[string]any{
			"assignee_id": e.users["agent"],
			"custom":      map[string]any{"resolution_code": "fully_resolved"},
		},
	})
	if err != nil {
		t.Fatalf("guarded transition with fields supplied: %v", err)
	}
	if out.Status != "resolved" {
		t.Errorf("status = %s, want resolved", out.Status)
	}
	if out.ResolvedAt == nil {
		t.Error("resolving must stamp resolved_at")
	}
	if out.ResolvedBy == nil || *out.ResolvedBy != e.users["agent"] {
		t.Errorf("resolved_by should record the actor, got %v", out.ResolvedBy)
	}

	// A comment is required to close.
	if _, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "closed"}); err == nil {
		t.Error("closing requires an explanation")
	}
	closed, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "closed", Comment: "confirmed with the user"})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if closed.ClosedAt == nil {
		t.Error("closing must stamp closed_at")
	}

	// Closed tickets are read-only.
	if _, err := e.svc.Update(ctx, closed.ID, UpdateInput{Title: strp("too late")}); err == nil {
		t.Error("a closed ticket must not accept edits")
	}
	if _, err := e.svc.AddComment(ctx, closed.ID, "still broken", "public", "comment"); err == nil {
		t.Error("replying on a closed ticket should ask for a reopen")
	}
	// Internal notes stay allowed after the fact: auditors annotate history.
	if _, err := e.svc.AddComment(ctx, closed.ID, "note for the record", "internal", "work_note"); err != nil {
		t.Errorf("internal notes on a closed ticket: %v", err)
	}
}

func TestCommentStampsFirstResponse(t *testing.T) {
	e := newEnv(t)
	tkt := e.create(e.as("requester"), CreateInput{Title: "first response timing"})

	if tkt.FirstResponseAt != nil {
		t.Fatal("a new ticket has not been responded to")
	}
	// The requester's own reply is not a first response. SLA uses the same rule.
	if _, err := e.svc.AddComment(e.as("requester"), tkt.ID, "any update?", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	still, err := e.svc.Get(e.as("agent"), tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if still.FirstResponseAt != nil {
		t.Fatal("a requester reply must not stamp first_response_at")
	}
	if _, err := e.svc.AddComment(e.as("agent"), tkt.ID, "we are on it", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	after, err := e.svc.Get(e.as("agent"), tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FirstResponseAt == nil {
		t.Error("the first staff public reply must stamp first_response_at")
	}
}

func TestTransitionAuditAndOutbox(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	tkt := e.create(ctx, CreateInput{Title: "audit me"})
	if _, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}

	acts, err := e.svc.Timeline(ctx, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawCreate, sawTransition bool
	for _, a := range acts {
		switch a.Action {
		case "created":
			sawCreate = true
		case "transitioned":
			sawTransition = true
			if a.NewValue != "in_progress" || a.OldValue != "new" {
				t.Errorf("transition activity wrong: %+v", a)
			}
		}
	}
	if !sawCreate || !sawTransition {
		t.Errorf("timeline incomplete: %+v", acts)
	}

	var pending int64
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type IN ('ticket.created','ticket.transitioned')`,
		e.tenantID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending < 2 {
		t.Errorf("expected outbox events for the mutations, got %d", pending)
	}
}

func TestSearchFiltersAndKeysetPagination(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	for i := 0; i < 7; i++ {
		e.create(ctx, CreateInput{
			Type: "incident", Title: fmt.Sprintf("vpn dropout number %d", i),
			Priority: "high", Tags: []string{"vpn"},
		})
	}
	e.create(ctx, CreateInput{Type: "service_request", Title: "request a monitor", Tags: []string{"hardware"}})

	high, err := e.svc.Search(ctx, repo.TicketFilter{Limit: 50, Priorities: []string{"high"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(high.Items) != 7 {
		t.Errorf("priority filter returned %d, want 7", len(high.Items))
	}
	vpn, err := e.svc.Search(ctx, repo.TicketFilter{Limit: 50, Tags: []string{"vpn"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(vpn.Items) != 7 {
		t.Errorf("tag filter returned %d, want 7", len(vpn.Items))
	}
	text, err := e.svc.Search(ctx, repo.TicketFilter{Limit: 50, Text: "dropout"})
	empty, err2 := e.svc.Search(ctx, repo.TicketFilter{Limit: 50, Text: "zzz-no-such-word"})
	if err != nil || err2 != nil {
		t.Fatalf("text search: %v %v", err, err2)
	}
	if len(text.Items) != 7 || len(empty.Items) != 0 {
		t.Errorf("full text matched %d and %d, want 7 and 0", len(text.Items), len(empty.Items))
	}
	byType, err := e.svc.Search(ctx, repo.TicketFilter{Limit: 50, Types: []string{"service_request"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(byType.Items) != 1 {
		t.Errorf("type filter returned %d, want 1", len(byType.Items))
	}

	// Walk the whole set two at a time and insist every ticket appears exactly once.
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		f := repo.TicketFilter{Limit: 2, Sort: "created_at", Desc: true}
		if cursor != "" {
			v, id, derr := DecodeCursor(cursor)
			if derr != nil {
				t.Fatal(derr)
			}
			f.CursorValue, f.CursorID = v, id
		}
		page, err := e.svc.Search(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			if seen[item.ID] {
				t.Fatalf("keyset pagination repeated %s", item.Number)
			}
			seen[item.ID] = true
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 8 {
		t.Errorf("pagination covered %d tickets, want 8", len(seen))
	}
}

func TestBulkReportsPerRowOutcomes(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	ids := []string{}
	for i := 0; i < 3; i++ {
		ids = append(ids, e.create(ctx, CreateInput{Title: fmt.Sprintf("bulk %d", i)}).ID)
	}
	resolved := e.create(ctx, CreateInput{Title: "already resolved"})
	if _, _, err := e.svc.Transition(ctx, resolved.ID, TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.Transition(ctx, resolved.ID, TransitionInput{
		To: "resolved", Comment: "fixed",
		Fields: map[string]any{"assignee_id": e.users["agent"], "custom": map[string]any{"resolution_code": "user_error"}},
	}); err != nil {
		t.Fatal(err)
	}
	ids = append(ids, resolved.ID)
	ids = append(ids, uuid.NewString()) // does not exist

	res, err := e.svc.Bulk(ctx, BulkInput{IDs: ids, AssigneeID: e.users["agent"]})
	if err != nil {
		t.Fatal(err)
	}
	if res.Requested != 5 || res.Succeeded != 4 || res.Failed != 1 {
		t.Errorf("bulk result wrong: %+v", res)
	}
	if res.Items[4].OK {
		t.Error("the missing ticket should have failed")
	}
}

func TestBulkStatusStillRespectsWorkflowGuards(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	tkt := e.create(ctx, CreateInput{Title: "bulk close attempt"})

	res, err := e.svc.Bulk(ctx, BulkInput{IDs: []string{tkt.ID}, Status: "closed"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Succeeded != 0 || res.Failed != 1 {
		t.Errorf("bulk must not walk around the workflow: %+v", res)
	}
}

func TestOptimisticLockRejectsStaleWrites(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	tkt := e.create(ctx, CreateInput{Title: "concurrent edit"})

	fresh := tkt.Version
	if _, err := e.svc.Update(ctx, tkt.ID, UpdateInput{Priority: strp("low"), ExpectedVersion: &fresh}); err != nil {
		t.Fatalf("the current version must apply: %v", err)
	}
	// The version the reader saw is now one write behind, so the second attempt is the
	// classic lost-update case and must fail loudly.
	stale := tkt.Version
	if _, err := e.svc.Update(ctx, tkt.ID, UpdateInput{Priority: strp("high"), ExpectedVersion: &stale}); err == nil {
		t.Error("a stale version must be rejected")
	} else if !errors.Is(err, ErrVersionConflict) {
		t.Errorf("want ErrVersionConflict, got %v", err)
	}
}

func TestLinksAndWatching(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	a := e.create(ctx, CreateInput{Title: "parent problem"})
	b := e.create(ctx, CreateInput{Title: "child symptom"})

	if err := e.svc.AddLink(ctx, b.ID, a.ID, "child_of"); err != nil {
		t.Fatalf("link: %v", err)
	}
	links, err := e.svc.Links(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].TargetNumber != a.Number {
		t.Errorf("links not recorded: %+v", links)
	}
	// Links are a set: the identical triple re-added is a silent no-op
	// (the same call answered 500 over HTTP before the ON CONFLICT fix).
	if err := e.svc.AddLink(ctx, b.ID, a.ID, "child_of"); err != nil {
		t.Errorf("duplicate link must be idempotent: %v", err)
	}
	if err := e.svc.AddLink(ctx, a.ID, a.ID, "related_to"); err == nil {
		t.Error("self links should be refused")
	}
	// one_parent is the real clash: a second parent target stays refused.
	d := e.create(ctx, CreateInput{Title: "other parent"})
	if err := e.svc.AddLink(ctx, b.ID, d.ID, "child_of"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a second parent must be refused: %v", err)
	}

	roCtx := e.as("readonly")
	if err := e.svc.Watch(roCtx, b.ID); err != nil {
		t.Fatalf("watch: %v", err)
	}
	people, err := e.svc.Participants(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range people {
		if p.UserID == e.users["readonly"] {
			found = true
		}
	}
	if !found {
		t.Errorf("watcher not recorded: %+v", people)
	}
	if err := e.svc.Unwatch(roCtx, b.ID); err != nil {
		t.Fatalf("unwatch: %v", err)
	}
}

func TestAttachmentsRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("requester")
	tkt := e.create(ctx, CreateInput{Title: "with attachment"})

	body := "the error screenshot, as text\n"
	att, err := e.svc.PutAttachment(ctx, tkt.ID, "notes.txt", "text/plain", stringReader(body))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if att.SizeBytes != int64(len(body)) {
		t.Errorf("size = %d, want %d", att.SizeBytes, len(body))
	}
	att2, rc, err := e.svc.OpenAttachment(ctx, att.ID)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if string(got) != body {
		t.Errorf("bytes differ: %q", got)
	}
	if att2.FileName != "notes.txt" {
		t.Errorf("name lost: %q", att2.FileName)
	}

	list, err := e.svc.Attachments(ctx, tkt.ID)
	if err != nil || len(list) != 1 {
		t.Errorf("list: %v %+v", err, list)
	}

	// Tenant isolation: the same user id holding a different tenant must not reach
	// another tenant's files.
	foreign := tenant.Actor{UserID: e.users["admin"], TenantID: uuid.NewString(), Role: tenant.RoleAdmin, Email: "x@example.test", Via: "test"}
	fctx := authz.WithGrant(tenant.WithActor(context.Background(), foreign), authz.GrantFor(foreign, nil))
	if _, _, err := e.svc.OpenAttachment(fctx, att.ID); err == nil {
		t.Error("attachments must not cross tenants")
	}
	// Staff may read them, though: the file belongs to a ticket they can see.
	if _, rc, err := e.svc.OpenAttachment(e.as("readonly"), att.ID); err != nil {
		t.Errorf("staff should read the attachment: %v", err)
	} else {
		rc.Close()
	}
}

func TestMyQueueSplitsBuckets(t *testing.T) {
	e := newEnv(t)
	agentCtx := e.as("agent")
	requesterCtx := e.as("requester")

	mine := e.create(agentCtx, CreateInput{Title: "please fix mine", AssigneeID: e.users["agent"]})
	e.create(requesterCtx, CreateInput{Title: "nobody has this yet"})

	q, err := e.svc.MyQueue(agentCtx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Assigned) != 1 || q.Assigned[0].ID != mine.ID {
		t.Errorf("assigned bucket wrong: %+v", q.Assigned)
	}
	if len(q.Unassigned) != 1 {
		t.Errorf("unassigned bucket wrong: %+v", q.Unassigned)
	}
	if q.OpenForMe != 1 {
		t.Errorf("open count = %d, want 1", q.OpenForMe)
	}
}

func TestSchemaMatchesTheSeededWorkflow(t *testing.T) {
	e := newEnv(t)
	schema, err := e.svc.Schema(e.as("agent"))
	if err != nil {
		t.Fatal(err)
	}
	if len(schema) != 3 {
		t.Fatalf("expected three shipped types, got %d", len(schema))
	}
	byName := map[string]SchemaType{}
	for _, s := range schema {
		byName[s.Name] = s
	}
	inc, ok := byName["incident"]
	if !ok {
		t.Fatal("incident type missing")
	}
	if inc.Default != "new" {
		t.Errorf("incident default = %q, want new", inc.Default)
	}
	if len(inc.Statuses) != 5 {
		t.Errorf("incident statuses = %d, want 5", len(inc.Statuses))
	}
	if len(inc.Fields) == 0 {
		t.Error("custom fields missing from the schema")
	}
	var resolveFields []string
	for _, tr := range inc.Transitions {
		if tr.ToStatus == "resolved" {
			resolveFields = tr.RequiredFields
		}
	}
	if len(resolveFields) != 2 {
		t.Errorf("resolve should demand two fields, got %v", resolveFields)
	}
}

func strp(s string) *string { return &s }

func stringReader(s string) io.Reader { return strings.NewReader(s) }

func TestCommentSizeBound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	tkt := e.create(ctx, CreateInput{Title: "comment bounds"})
	if _, err := e.svc.AddComment(ctx, tkt.ID, strings.Repeat("x", MaxCommentBytes), "public", "comment"); err != nil {
		t.Errorf("a comment of exactly the bound must be accepted: %v", err)
	}
	if _, err := e.svc.AddComment(ctx, tkt.ID, strings.Repeat("x", MaxCommentBytes+1), "public", "comment"); err == nil {
		t.Error("an oversized comment must be refused as invalid")
	}
}

func TestSearchDoesNotLeakInternalWorkNotesToRequesters(t *testing.T) {
	e := newEnv(t)
	reqCtx := e.as("requester")
	agentCtx := e.as("agent")

	tkt := e.create(reqCtx, CreateInput{Title: "printer jammed on floor 3"})
	if _, err := e.svc.AddComment(agentCtx, tkt.ID, "public reply: checking toner cartridge", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddComment(agentCtx, tkt.ID, "internal note: canary_secret_token_99182", "internal", "work_note"); err != nil {
		t.Fatal(err)
	}

	// Requester can find their ticket by public comment text...
	pubPage, err := e.svc.Search(reqCtx, repo.TicketFilter{Text: "toner"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pubPage.Items) != 1 || pubPage.Items[0].ID != tkt.ID {
		t.Fatalf("requester should match public comment, got %d items", len(pubPage.Items))
	}

	// ...but must NEVER match an internal work note keyword.
	leakPage, err := e.svc.Search(reqCtx, repo.TicketFilter{Text: "canary_secret_token_99182"})
	if err != nil {
		t.Fatal(err)
	}
	if len(leakPage.Items) != 0 {
		t.Fatalf("requester search leaked internal work note: matched %d tickets", len(leakPage.Items))
	}

	// Staff with tickets:assign CAN search internal work notes.
	staffPage, err := e.svc.Search(agentCtx, repo.TicketFilter{Text: "canary_secret_token_99182"})
	if err != nil {
		t.Fatal(err)
	}
	if len(staffPage.Items) != 1 || staffPage.Items[0].ID != tkt.ID {
		t.Fatalf("agent should match internal work note, got %d items", len(staffPage.Items))
	}
}

func TestTicketMergeTransfersWatchersAndCrossReferences(t *testing.T) {
	e := newEnv(t)
	reqCtx := e.as("requester")
	agentCtx := e.as("agent")

	target := e.create(agentCtx, CreateInput{Title: "Primary VPN outage"})
	source := e.create(reqCtx, CreateInput{Title: "Duplicate VPN issue", Description: "Cannot connect from home"})

	merged, err := e.svc.Merge(agentCtx, source.Number, target.Number, "consolidated under primary incident")
	if err != nil {
		t.Fatalf("Merge failed: %v", err)
	}
	if merged.ID != target.ID {
		t.Fatalf("expected merged ticket %s, got %s", target.ID, merged.ID)
	}

	// Source ticket must now be closed and point at target via merged_into_id.
	srcAfter, err := e.svc.Get(agentCtx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if srcAfter.StatusCategory != "closed" {
		t.Errorf("source status category = %s, want closed", srcAfter.StatusCategory)
	}
	if srcAfter.MergedIntoID == nil || *srcAfter.MergedIntoID != target.ID {
		t.Errorf("source merged_into_id = %v, want %s", srcAfter.MergedIntoID, target.ID)
	}
	if srcAfter.MergedIntoNo != target.Number {
		t.Errorf("source merged_into_number = %q, want %s", srcAfter.MergedIntoNo, target.Number)
	}

	// Source requester must now be a participant/watcher on the target ticket.
	parts, err := e.svc.Participants(agentCtx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundReq := false
	for _, p := range parts {
		if p.UserID == e.users["requester"] {
			foundReq = true
			break
		}
	}
	if !foundReq {
		t.Errorf("requester of merged duplicate was not added as watcher on primary ticket")
	}

	// Merging an already-merged ticket must fail cleanly.
	if _, err := e.svc.Merge(agentCtx, source.Number, target.Number, "again"); !errors.Is(err, ErrClosed) {
		t.Errorf("expected ErrClosed on re-merge, got %v", err)
	}
}

func TestMergeRejectsTerminalTarget(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	for _, status := range []string{"resolved", "closed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			source := e.create(ctx, CreateInput{Title: "Open duplicate for " + status})
			target := e.create(ctx, CreateInput{Title: "Terminal target " + status})
			if status == "canceled" {
				if _, err := e.pool.Exec(context.Background(), `
					INSERT INTO ticket_statuses (tenant_id, ticket_type_id, name, label, category, is_default, is_final, sort)
					VALUES ($1, $2, 'canceled', 'Canceled', 'canceled', false, true, 60)
					ON CONFLICT (tenant_id, ticket_type_id, name) DO NOTHING`,
					e.tenantID, target.TicketTypeID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := repo.NewTickets(e.pool).UpdateTicket(context.Background(), e.tenantID, target.ID, map[string]any{
				"status": status,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.Merge(ctx, source.ID, target.ID, "invalid target"); !errors.Is(err, ErrInvalid) {
				t.Fatalf("merge into %s target: %v, want ErrInvalid", status, err)
			}
		})
	}
}

func TestCommentCollisionAndPresence(t *testing.T) {
	e := newEnv(t)
	agentCtx := e.as("agent")
	adminCtx := e.as("admin")

	tkt := e.create(agentCtx, CreateInput{Title: "collision check ticket"})
	c1, err := e.svc.AddComment(agentCtx, tkt.ID, "first agent reply", "public", "comment")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := e.svc.AddComment(adminCtx, tkt.ID, "admin jumped in with an update", "public", "comment")
	if err != nil {
		t.Fatal(err)
	}

	// Agent tries to post a public reply while only having seen c1 -> 409 collision.
	_, err = e.svc.AddComment(agentCtx, tkt.ID, "overlapping reply", "public", "comment", CommentOptions{
		LastCommentID: c1.ID,
	})
	if !errors.Is(err, ErrCollisionDetected) {
		t.Fatalf("expected ErrCollisionDetected when LastCommentID is stale, got %v", err)
	}

	// Passing the up-to-date LastCommentID succeeds.
	if _, err := e.svc.AddComment(agentCtx, tkt.ID, "acknowledged admin update", "public", "comment", CommentOptions{
		LastCommentID: c2.ID,
	}); err != nil {
		t.Fatalf("expected comment with fresh LastCommentID to succeed: %v", err)
	}

	// Presence heartbeats list other viewers/typers.
	if _, err := e.svc.ReportPresence(agentCtx, tkt.ID, "typing"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ReportPresence(adminCtx, tkt.ID, "viewing"); err != nil {
		t.Fatal(err)
	}
	pres, err := e.svc.ListPresence(agentCtx, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pres) != 2 {
		t.Fatalf("expected 2 active presence entries, got %d", len(pres))
	}
}

func TestMacrosChecklistsResolveGateAndTimeTracking(t *testing.T) {
	e := newEnv(t)
	adminCtx := e.as("admin")
	agentCtx := e.as("agent")

	tkt := e.create(agentCtx, CreateInput{Title: "VPN gateway cert renewal"})
	if _, _, err := e.svc.Transition(agentCtx, tkt.ID, TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}

	// 1. Add a required checklist item -> resolving must be blocked until checked.
	cl, err := e.svc.UpsertChecklistItem(agentCtx, tkt.ID, ChecklistInput{
		Title:    "Verify certificate chain on standby node",
		Required: true,
	})
	if err != nil {
		t.Fatalf("UpsertChecklistItem: %v", err)
	}
	_, _, err = e.svc.Transition(agentCtx, tkt.ID, TransitionInput{
		To:      "resolved",
		Comment: "trying to resolve early",
		Fields:  map[string]any{"assignee_id": e.users["agent"], "custom": map[string]any{"resolution_code": "fully_resolved"}},
	})
	if !errors.Is(err, ErrTransition) {
		t.Fatalf("expected ErrTransition when required checklist item is unchecked, got %v", err)
	}

	// Check the required item -> resolving now succeeds.
	if _, err := e.svc.ToggleChecklistItem(agentCtx, tkt.ID, cl.ID, true); err != nil {
		t.Fatalf("ToggleChecklistItem: %v", err)
	}

	// 2. Create and apply a macro with variable interpolation + tag/priority actions.
	_, err = e.svc.UpsertMacro(adminCtx, MacroInput{
		Name:              "cert-renewed",
		Visibility:        "shared",
		BodyTemplate:      "Hello {{requester.name}}, ticket {{ticket.number}} ({{ticket.title}}) has been updated by {{agent.name}}.",
		CommentVisibility: "public",
		Actions: MacroActions{
			Priority: "low",
			AddTags:  []string{"cert", "renewed"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertMacro: %v", err)
	}
	macroRes, err := e.svc.ApplyMacro(agentCtx, tkt.ID, "cert-renewed", false)
	if err != nil {
		t.Fatalf("ApplyMacro: %v", err)
	}
	if !strings.Contains(macroRes.RenderedBody, tkt.Number) || !strings.Contains(macroRes.RenderedBody, "VPN gateway cert renewal") {
		t.Errorf("unexpected rendered macro body: %q", macroRes.RenderedBody)
	}
	if macroRes.Ticket == nil || macroRes.Ticket.Priority != "low" {
		t.Errorf("macro priority action did not apply: %+v", macroRes.Ticket)
	}

	// 3. Log time and verify entries.
	if _, err := e.svc.LogTime(agentCtx, tkt.ID, TimeLogInput{
		Minutes:  45,
		Billable: true,
		Note:     "Replaced TLS cert and verified health checks",
	}); err != nil {
		t.Fatalf("LogTime: %v", err)
	}
	entries, err := e.svc.ListTimeEntries(agentCtx, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Minutes != 45 || !entries[0].Billable {
		t.Fatalf("unexpected time entries: %+v", entries)
	}
	if _, err := e.svc.LogTime(agentCtx, tkt.ID, TimeLogInput{
		Minutes: 15, WorkDate: "2026-99-42",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid work_date: %v, want ErrInvalid", err)
	}

	// Resolve now succeeds since required checklist item is done.
	if _, _, err := e.svc.Transition(agentCtx, tkt.ID, TransitionInput{
		To:      "resolved",
		Comment: "completed",
		Fields:  map[string]any{"assignee_id": e.users["agent"], "custom": map[string]any{"resolution_code": "fully_resolved"}},
	}); err != nil {
		t.Fatalf("expected resolve to succeed after completing required checklist item: %v", err)
	}
}

func TestCommentAndAttachmentMutationGuards(t *testing.T) {
	e := newEnv(t)
	tkt := e.create(e.as("agent"), CreateInput{Title: "readonly mutation guard"})
	readonly := e.as("readonly")

	if _, err := e.svc.AddComment(readonly, tkt.ID, "I should not change this", "public", "comment"); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("readonly comment: %v, want denial", err)
	}
	if _, err := e.svc.PutAttachment(readonly, tkt.ID, "probe.txt", "text/plain", strings.NewReader("no")); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("readonly attachment: %v, want denial", err)
	}
	if err := e.svc.Watch(readonly, tkt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddComment(readonly, tkt.ID, "watcher follow-up", "public", "comment"); err != nil {
		t.Fatalf("participating watcher comment: %v", err)
	}
	if _, err := e.svc.AddComment(e.as("agent"), tkt.ID, "not a public note", "public", "work_note"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("public work note: %v, want ErrInvalid", err)
	}

	request := e.create(e.as("requester"), CreateInput{Title: "requester first response guard"})
	if _, err := e.svc.AddComment(e.as("requester"), request.ID, "more details", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	after, err := e.svc.Get(e.as("requester"), request.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FirstResponseAt != nil {
		t.Fatal("requester reply stamped first_response_at")
	}
}

func TestChecklistUpdateCannotCrossTickets(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	a := e.create(ctx, CreateInput{Title: "checklist owner A"})
	b := e.create(ctx, CreateInput{Title: "checklist owner B"})
	item, err := e.svc.UpsertChecklistItem(ctx, a.ID, ChecklistInput{Title: "A-only step"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpsertChecklistItem(ctx, b.ID, ChecklistInput{
		ID: item.ID, Title: "cross-ticket overwrite",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-ticket checklist update: %v, want ErrNotFound", err)
	}
	items, err := e.svc.ListChecklist(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "A-only step" {
		t.Fatalf("ticket A checklist was altered: %+v", items)
	}
}

func TestUpdateAddsNewPrincipalsAsParticipants(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	tkt := e.create(admin, CreateInput{Title: "new assignee visibility"})
	assigneeID := e.users["requester"]
	if _, err := e.svc.Update(admin, tkt.ID, UpdateInput{AssigneeID: &assigneeID}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Get(e.as("requester"), tkt.ID); err != nil {
		t.Fatalf("new own-only assignee cannot read ticket: %v", err)
	}

	tkt2 := e.create(admin, CreateInput{Title: "new requester visibility"})
	requesterID := e.users["requester"]
	if _, err := e.svc.Update(admin, tkt2.ID, UpdateInput{RequesterID: &requesterID}); err != nil {
		t.Fatal(err)
	}
	var participants int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM ticket_participants
		WHERE ticket_id = $1 AND user_id = $2`, tkt2.ID, requesterID).Scan(&participants); err != nil {
		t.Fatal(err)
	}
	if participants != 1 {
		t.Fatalf("new requester participant rows = %d, want 1", participants)
	}
}

func TestPersonalMacroOwnership(t *testing.T) {
	e := newEnv(t)
	var otherID string
	email := "other-agent-" + uuid.NewString()[:8] + "@example.test"
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash)
		VALUES ($1, 'Other Agent', 'x') RETURNING id`, email).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, 'agent')`,
		e.tenantID, otherID); err != nil {
		t.Fatal(err)
	}
	ownerCtx := e.as("agent")
	otherCtx := e.asUser(otherID, "agent")
	if _, err := e.svc.UpsertMacro(ownerCtx, MacroInput{
		Name: "my-private-reply", Visibility: "personal", BodyTemplate: "private",
	}); err != nil {
		t.Fatal(err)
	}
	list, err := e.svc.ListMacros(otherCtx)
	if err != nil {
		t.Fatal(err)
	}
	for _, macro := range list {
		if macro.Name == "my-private-reply" {
			t.Fatal("another agent can list a personal macro")
		}
	}
	if err := e.svc.DeleteMacro(otherCtx, "my-private-reply"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another agent deleted personal macro: %v", err)
	}
	if _, err := e.svc.UpsertMacro(otherCtx, MacroInput{
		Name: "my-private-reply", Visibility: "personal", BodyTemplate: "overwrite",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("another agent overwrote personal macro: %v", err)
	}
	adminList, err := e.svc.ListMacros(e.as("admin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, macro := range adminList {
		if macro.Name == "my-private-reply" {
			t.Fatal("admin listed another user's personal macro")
		}
	}
	if _, err := e.svc.UpsertMacro(e.as("admin"), MacroInput{
		Name: "my-private-reply", Visibility: "personal", BodyTemplate: "admin correction",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("admin overwrote another user's personal macro: %v", err)
	}
	if err := e.svc.DeleteMacro(e.as("admin"), "my-private-reply"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("admin deleted another user's personal macro: %v", err)
	}
}
