package ai_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	aisvc "github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	ai       *aisvc.Service
	kb       *kb.Service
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
	// no QUIK_LLM_* here on purpose: the keyword world is the tested world
	cfg.LLM.BaseURL, cfg.LLM.APIKey, cfg.LLM.Enabled = "", "", false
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'REQ') RETURNING id`,
		"ai"+suffix, "AI "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("default workflow: %v", err)
	}

	e := &env{t: t, pool: pool, cfg: cfg, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "agent", "requester"} {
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

	e.ai = aisvc.New(cfg, pool, logger)
	if e.ai.Available() {
		t.Fatal("test tenant must run keyword-only")
	}
	e.kb = kb.New(cfg, pool, logger)
	e.kb.SetAI(e.ai)
	ticketSvc := tickets.New(cfg, pool, logger)
	e.tickets = ticketSvc
	e.ai.SetTickets(ticketSvc)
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

func (e *env) ticket(who context.Context, typ, title, desc string) string {
	e.t.Helper()
	tk, err := e.tickets.Create(who, tickets.CreateInput{
		Type: typ, Title: title, Description: desc,
	})
	if err != nil {
		e.t.Fatalf("create ticket: %v", err)
	}
	return tk.Number
}

// With no LLM configured the dedupe engine still catches near-duplicates via
// trigram+FTS, and a "cannot login" incident gets a useful triage verdict.
func TestTriageKeywordWorld(t *testing.T) {
	e := newEnv(t)
	first := e.ticket(e.as("agent"), "incident",
		"Production login page is down", "All users cannot login to the production portal, urgent outage")
	dup := e.ticket(e.as("agent"), "incident",
		"Production login page is down again", "Users cannot login, production portal outage, everyone locked out")
	_ = dup

	sug, err := e.ai.Triage(e.as("agent"), first)
	if err != nil {
		t.Fatal(err)
	}
	if sug.Engine != "keywords" {
		t.Fatalf("expected keyword engine, got %s", sug.Engine)
	}
	if sug.Type != "incident" {
		t.Fatalf("keyword classifier should call this an incident: %+v", sug)
	}
	if sug.Priority != "critical" && sug.Priority != "high" {
		t.Fatalf("urgent language should lift priority: %+v", sug)
	}
	// the second filing is near-identical → dedupe hint fires
	sug2, err := e.ai.Triage(e.as("agent"), dup)
	if err != nil {
		t.Fatal(err)
	}
	if sug2.Duplicate == nil {
		t.Fatalf("expected a duplicate hint for the re-filed outage: %+v", sug2)
	}
	if !strings.Contains(sug2.Duplicate.Title, first) {
		t.Fatalf("duplicate should point at the original: %+v", sug2.Duplicate)
	}
	// and the suggestion is logged for audit
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ai_triage_log WHERE tenant_id = $1`, e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("triage should leave an audit trail, got %d rows", n)
	}
}

// Extractive summaries for a caller without tickets:assign omit internal notes.
func TestSummarizeOmitsInternalNotes(t *testing.T) {
	e := newEnv(t)
	num := e.ticket(e.as("requester"), "incident", "Lobby printer jam", "the lobby printer is jammed")
	if _, err := e.tickets.AddComment(e.as("agent"), num, "Public paper tray was empty.", "public", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.tickets.AddComment(e.as("agent"), num, "Internal payroll export is sitting on that printer.", "internal", ""); err != nil {
		t.Fatal(err)
	}
	out, err := e.ai.Summarize(e.as("requester"), num)
	if err != nil {
		t.Fatal(err)
	}
	sum, _ := out["summary"].(string)
	if strings.Contains(sum, "payroll export") {
		t.Fatalf("requester summary leaked an internal note: %q", sum)
	}
	if !strings.Contains(sum, "paper tray") {
		t.Fatalf("requester summary should keep the public comment: %q", sum)
	}
	staff, err := e.ai.Summarize(e.as("agent"), num)
	if err != nil {
		t.Fatal(err)
	}
	staffSum, _ := staff["summary"].(string)
	if !strings.Contains(staffSum, "payroll export") {
		t.Fatalf("staff summary should include the internal note: %q", staffSum)
	}
}

// A requester's similar-ticket query stays on tickets they could open.
// Watching the other ticket brings it into scope; staff are unscoped.
func TestSimilarTicketsParticipantScoped(t *testing.T) {
	e := newEnv(t)
	agentTK := e.ticket(e.as("agent"), "incident", "VPN keeps dropping on laptops", "the vpn disconnects every few minutes on company laptops")
	reqTK := e.ticket(e.as("requester"), "incident", "VPN drops every few minutes", "vpn keeps disconnecting every few minutes on my laptop")

	hits, err := e.ai.SimilarTickets(e.as("requester"), reqTK, 5)
	if err != nil {
		t.Fatal(err)
	}
	if hitHas(hits, agentTK) {
		t.Fatalf("non-staff similar leaked %s: %+v", agentTK, hits)
	}
	sug, err := e.ai.Triage(e.as("requester"), reqTK)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range sug.Duplicates {
		if strings.Contains(d.Title, agentTK) {
			t.Fatalf("triage leaked %s: %+v", agentTK, sug.Duplicates)
		}
	}

	if err := db.RunInTenantTx(context.Background(), e.pool, e.tenantID, func(ctx context.Context, q db.Querier) error {
		_, err := q.Exec(ctx, `
			INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
			SELECT $1, t.id, $2::uuid, 'watcher'
			FROM tickets t
			WHERE t.tenant_id = $1 AND t.number = $3
			ON CONFLICT (ticket_id, user_id) DO NOTHING`,
			e.tenantID, e.users["requester"], agentTK)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hits, err = e.ai.SimilarTickets(e.as("requester"), reqTK, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !hitHas(hits, agentTK) {
		t.Fatalf("a watcher should see the ticket they follow: %+v", hits)
	}
	hits, err = e.ai.SimilarTickets(e.as("agent"), agentTK, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !hitHas(hits, reqTK) {
		t.Fatalf("staff similar should see the requester twin: %+v", hits)
	}
}

// Internal note text lives in comment_vector. A non-staff viewer must not
// match it; staff still can. Both tickets belong to the requester, so this
// is the comment filter and not the participant filter.
func TestSimilarSkipsInternalCommentVector(t *testing.T) {
	e := newEnv(t)
	source := e.ticket(e.as("requester"), "incident", "Zebra quantum filament shortage", "the lab is out of zebra quantum filament")
	other := e.ticket(e.as("requester"), "service_request", "Mouse battery replacement", "the mouse battery died")
	if _, err := e.tickets.AddComment(e.as("agent"), other, "zebra quantum filament shortage confirmed in the lab notes", "internal", ""); err != nil {
		t.Fatal(err)
	}
	hits, err := e.ai.SimilarTickets(e.as("requester"), source, 5)
	if err != nil {
		t.Fatal(err)
	}
	if hitHas(hits, other) {
		t.Fatalf("non-staff similar matched an internal note: %+v", hits)
	}
	hits, err = e.ai.SimilarTickets(e.as("agent"), source, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !hitHas(hits, other) {
		t.Fatalf("staff similar should match comment_vector: %+v", hits)
	}
}

func hitHas(hits []aisvc.Hit, number string) bool {
	for _, h := range hits {
		if strings.Contains(h.Title, number) {
			return true
		}
	}
	return false
}

// "Has anyone reported this?" works without an LLM.
func TestSimilarTicketsKeyword(t *testing.T) {
	e := newEnv(t)
	n1 := e.ticket(e.as("agent"), "incident", "VPN keeps dropping on laptops", "the vpn disconnects every few minutes on company laptops")
	n2 := e.ticket(e.as("agent"), "incident", "VPN drops every few minutes", "vpn keeps disconnecting every few minutes on my laptop")
	e.ticket(e.as("agent"), "service_request", "New mouse needed", "my mouse died, need a replacement")

	hits, err := e.ai.SimilarTickets(e.as("agent"), n1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || !strings.Contains(hits[0].Title, n2) {
		t.Fatalf("the vpn twin should rank first: %+v", hits)
	}
}

// The knowledge-base acceptance line: a fresh "cannot login" style query
// surfaces the right article with no LLM present.
func TestSemanticArticlesKeywordFallback(t *testing.T) {
	e := newEnv(t)
	if _, err := e.kb.UpsertSpace(e.as("admin"), "IT", "", false); err != nil {
		t.Fatal(err)
	}
	art, err := e.kb.CreateArticle(e.as("admin"), kb.ArticleInput{
		Space: "IT", Title: "Reset your password in self-service",
		Body: "If you cannot login because your password expired: reset it in self-service via Forgot password.",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), art.Number, to); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := e.ai.SemanticArticles(e.as("agent"), "I cannot login, my password expired", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("keyword fallback must surface the password article")
	}
	if !strings.Contains(hits[0].Title, art.Number) {
		t.Fatalf("wrong article on top: %+v", hits)
	}
}

// Extractive summaries give an agent the state of play with no model.
func TestExtractiveSummary(t *testing.T) {
	e := newEnv(t)
	num := e.ticket(e.as("agent"), "incident", "Billing export times out", "the monthly billing export hangs and then errors")
	if _, err := e.tickets.AddComment(e.as("agent"), num, "Confirmed: the job dies on the 2024 archive shard.", "public", ""); err != nil {
		t.Fatal(err)
	}
	out, err := e.ai.Summarize(e.as("agent"), num)
	if err != nil {
		t.Fatal(err)
	}
	if out["engine"] != "extract" {
		t.Fatalf("expected extractive engine: %v", out)
	}
	sum, _ := out["summary"].(string)
	if !strings.Contains(sum, "Billing export") || !strings.Contains(sum, "archive shard") {
		t.Fatalf("summary should carry title + latest activity: %q", sum)
	}
}

// Triage over someone else's ticket must respect ticket visibility: a
// requester triaging a ticket they cannot see is denied.
func TestTriageVisibilityRespected(t *testing.T) {
	e := newEnv(t)
	num := e.ticket(e.as("agent"), "incident", "Secret payroll export broken", "the payroll export fails")
	if _, err := e.ai.Triage(e.as("requester"), num); err == nil {
		t.Fatal("requester must not triage a ticket they cannot see")
	}
}

func TestUnknownTicketRefIsNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	if _, err := e.ai.Triage(ctx, "INC-999999"); !errors.Is(err, aisvc.ErrNotFound) {
		t.Fatalf("triage unknown ref: %v, want ErrNotFound", err)
	}
	if _, err := e.ai.SimilarTickets(ctx, "INC-999999", 3); !errors.Is(err, aisvc.ErrNotFound) {
		t.Fatalf("similar unknown ref: %v, want ErrNotFound", err)
	}
	if _, err := e.ai.Summarize(ctx, "INC-999999"); !errors.Is(err, aisvc.ErrNotFound) {
		t.Fatalf("summarize unknown ref: %v, want ErrNotFound", err)
	}
}
