package problem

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

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// env is one isolated tenant with the problem service wired the way the CLI
// wires production, plus the services needed to make real tickets and KB
// articles for fixtures.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	problem  *Service
	tickets  *tickets.Service
	kb       *kb.Service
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
		`INSERT INTO tenants (slug, name) VALUES ($1, $2) RETURNING id`,
		"pb"+suffix, "Problem "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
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
			t.Fatalf("create membership: %v", err)
		}
		e.users[role] = id
	}

	e.problem = New(cfg, pool, logger)
	e.tickets = tickets.New(cfg, pool, logger)
	e.kb = kb.New(cfg, pool, logger)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	id := e.users[role]
	actor := tenant.Actor{UserID: id, TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	return authz.WithGrant(ctx, authz.GrantFor(actor, nil))
}

func (e *env) ticket(role, title string) repo.Ticket {
	e.t.Helper()
	tk, err := e.tickets.Create(e.as(role), tickets.CreateInput{Type: "incident", Title: title})
	if err != nil {
		e.t.Fatalf("create ticket: %v", err)
	}
	return tk
}

func (e *env) article(role, title string) repo.KBArticle {
	e.t.Helper()
	ctx := e.as(role)
	if _, err := e.kb.UpsertSpace(ctx, "kb-space", "", false); err != nil {
		e.t.Fatalf("space: %v", err)
	}
	a, err := e.kb.CreateArticle(ctx, kb.ArticleInput{Space: "kb-space", Title: title, Body: "body"})
	if err != nil {
		e.t.Fatalf("article: %v", err)
	}
	return a
}

func TestProblemLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	tk := e.ticket("agent", "vpn keeps dropping")
	p, err := e.problem.Create(ctx, CreateInput{
		Title: "VPN flaps", Severity: "high", Tickets: []string{tk.Number},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Number, "PROB-") {
		t.Fatalf("number %q does not look like PROB-####", p.Number)
	}
	if len(p.LinkedTickets) != 1 || p.LinkedTickets[0].ID != tk.ID {
		t.Fatalf("ticket link from create missing: %+v", p.LinkedTickets)
	}

	// The state machine runs before the guards: new→fix is simply not an
	// edge; new→closed is an edge that the "no closing without cause" guard
	// must refuse.
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "fix"}); !errors.Is(err, ErrState) {
		t.Errorf("new→fix: want state error, got %v", err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "closed"}); !errors.Is(err, ErrGuard) {
		t.Errorf("close without cause: want guard, got %v", err)
	}
	// new → assess works; skipping to fix does not.
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "assess"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "known_error"}); !errors.Is(err, ErrState) {
		t.Errorf("assess→known_error: want state error, got %v", err)
	}

	cause := "flaky uplink driver"
	if _, err := e.problem.Update(ctx, p.Number, UpdateInput{Cause: &cause}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.AddWhy(ctx, p.Number, repo.Why{Question: "why?", Answer: "driver"}); err != nil {
		t.Fatal(err)
	}
	p, err = e.problem.SetFishbone(ctx, p.Number, map[string][]string{"technology": {"driver"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.FiveWhys) != 1 || len(p.Fishbone["technology"]) != 1 {
		t.Fatalf("RCA evidence lost: whys=%v fishbone=%v", p.FiveWhys, p.Fishbone)
	}

	// known_error needs the article — promote one and attach.
	art := e.article("agent", "VPN driver workaround")
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "investigate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "fix"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "known_error"}); !errors.Is(err, ErrGuard) {
		t.Errorf("known_error without article: want guard, got %v", err)
	}
	if _, err := e.problem.AttachKnownError(ctx, p.Number, art.Number); err != nil {
		t.Fatal(err)
	}
	// The KB article really flips kind (known errors filter on it everywhere).
	got, err := e.kb.Get(e.as("admin"), art.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != "known_error" {
		t.Errorf("article kind after promote = %q, want known_error", got.Kind)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "known_error"}); err != nil {
		t.Fatalf("known_error with article: %v", err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "closed"}); err != nil {
		t.Fatalf("close with cause: %v", err)
	}

	// Closed problems are immutable.
	title := "nope"
	if _, err := e.problem.Update(ctx, p.Number, UpdateInput{Title: &title}); !errors.Is(err, ErrState) {
		t.Errorf("update on closed: want state error, got %v", err)
	}
}

func TestProblemRequesterDenied(t *testing.T) {
	e := newEnv(t)
	var denied authz.ErrDenied
	if _, err := e.problem.Create(e.as("requester"), CreateInput{Title: "nope"}); !errors.As(err, &denied) {
		t.Errorf("requester create: want denial, got %v", err)
	}
	if _, _, err := e.problem.Search(e.as("requester"), "", "", "", 0); !errors.As(err, &denied) {
		t.Errorf("requester search: want denial, got %v", err)
	}
}

func TestMajorIncidentFlow(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("manager")

	tk := e.ticket("agent", "email outage")
	d, err := e.problem.Declare(ctx, DeclareInput{Ticket: tk.Number, Severity: "critical", Impact: "mail down"})
	if err != nil {
		t.Fatal(err)
	}
	if d.PIRStatus != "pending" {
		t.Fatalf("fresh declaration PIR = %q", d.PIRStatus)
	}
	if _, err := e.problem.Declare(ctx, DeclareInput{Ticket: tk.Number, Severity: "high"}); !errors.Is(err, repo.ErrAlreadyDeclared) {
		t.Errorf("double declare: want already-declared, got %v", err)
	}
	// Requester cannot declare.
	tk2 := e.ticket("agent", "second outage")
	var denied authz.ErrDenied
	if _, err := e.problem.Declare(e.as("requester"), DeclareInput{Ticket: tk2.Number, Severity: "high"}); !errors.As(err, &denied) {
		t.Errorf("requester declare: want denial, got %v", err)
	}

	if _, err := e.problem.PostComm(ctx, tk.Number, CommInput{Kind: "public", Body: "investigating"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.CompletePIR(ctx, tk.Number, "notes"); !errors.Is(err, ErrState) {
		// PIR may complete before resolve (review can start while the fix
		// ships) — what must NOT work is completing it twice.
		t.Logf("PIR before resolve allowed: %v", err)
	}
	if _, err := e.problem.CompletePIR(ctx, tk.Number, "again"); !errors.Is(err, ErrState) {
		t.Errorf("second PIR: want state error, got %v", err)
	}
	if _, err := e.problem.ResolveIncident(ctx, tk.Number); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.ResolveIncident(ctx, tk.Number); !errors.Is(err, ErrState) {
		t.Errorf("double resolve: want state error, got %v", err)
	}

	full, err := e.problem.GetIncident(ctx, tk.Number)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Comms) != 1 || full.Comms[0].Body != "investigating" {
		t.Errorf("comms log wrong: %+v", full.Comms)
	}
	if full.PIRStatus != "complete" || full.PIRNotes != "notes" {
		t.Errorf("PIR not tracked: %+v", full)
	}

	open, err := e.problem.ListIncidents(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Errorf("PIR-open filter still returns %d rows after completion", len(open))
	}
	all, err := e.problem.ListIncidents(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Errorf("incident list = %d rows, want 1", len(all))
	}
}

// TestProblemTenantIsolation: a second tenant's actors must not see or touch
// the first tenant's problems or declarations by number.
func TestProblemTenantIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	tk := e.ticket("agent", "isolated outage")
	if _, err := e.problem.Declare(ctx, DeclareInput{Ticket: tk.Number, Severity: "high"}); err != nil {
		t.Fatal(err)
	}
	p, err := e.problem.Create(ctx, CreateInput{Title: "secret problem"})
	if err != nil {
		t.Fatal(err)
	}

	suffix := uuid.NewString()[:10]
	var tid string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO tenants (slug, name) VALUES ($1,$2) RETURNING id`,
		"pz"+suffix, "Other "+suffix).Scan(&tid); err != nil {
		t.Fatal(err)
	}
	defer e.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tid)
	var uid string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1,'x','x') RETURNING id`,
		"x"+suffix+"@example.test").Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'admin')`, tid, uid); err != nil {
		t.Fatal(err)
	}
	other := tenant.Actor{UserID: uid, TenantID: tid, Role: "admin", Email: "x", Via: "test"}
	octx := authz.WithGrant(tenant.WithActor(context.Background(), other), authz.GrantFor(other, nil))

	if _, err := e.problem.Get(octx, p.Number); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-tenant problem get: want not-found, got %v", err)
	}
	if _, err := e.problem.GetIncident(octx, tk.Number); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-tenant incident get: want not-found, got %v", err)
	}
	if _, err := e.problem.Declare(octx, DeclareInput{Ticket: tk.Number, Severity: "high"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-tenant declare: want not-found, got %v", err)
	}
	ps, _, err := e.problem.Search(octx, "", "", "", 0)
	if err != nil || len(ps) != 0 {
		t.Errorf("cross-tenant search leaked %d rows: %v", len(ps), err)
	}
}

// Two transitions from the same (stale) base fired simultaneously used to
// both return 200 with the last committer silently winning — the loser's
// transition was from a state that no longer existed. Exactly one may act;
// the other must face the illegal-transition error (same doctrine as the
// catalog/change decision locks; measured broken on the live stack).
func TestConcurrentTransitionsSingleWinner(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	p, err := e.problem.Create(ctx, CreateInput{Title: "stale-base race"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: "assess"}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type out struct {
		to  string
		err error
	}
	ch := make(chan out, 2)
	for _, to := range []string{"investigate", "new"} {
		go func(to string) {
			<-start
			_, err := e.problem.Transition(ctx, p.Number, TransitionInput{To: to})
			ch <- out{to, err}
		}(to)
	}
	close(start)
	a, b := <-ch, <-ch
	if (a.err == nil) == (b.err == nil) {
		t.Fatalf("exactly one transition must win: %v=%v %v=%v", a.to, a.err, b.to, b.err)
	}
}

// A second PIR used to overwrite notes and emit another incident.pir_completed.
// The locked update matches only pir_status = pending, so the loser is ErrState.
func TestSecondCompletePIRReturnsState(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("manager")
	tk := e.ticket("agent", "pir once")
	if _, err := e.problem.Declare(ctx, DeclareInput{Ticket: tk.Number, Severity: "high"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.CompletePIR(ctx, tk.Number, "first write"); err != nil {
		t.Fatalf("first PIR: %v", err)
	}
	if _, err := e.problem.CompletePIR(ctx, tk.Number, "overwrite"); !errors.Is(err, ErrState) {
		t.Fatalf("second PIR: %v, want ErrState", err)
	}
	got, err := e.problem.GetIncident(ctx, tk.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.PIRStatus != "complete" || got.PIRNotes != "first write" {
		t.Fatalf("PIR overwritten: status=%s notes=%q", got.PIRStatus, got.PIRNotes)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM outbox_events
		WHERE tenant_id = $1 AND event_type = 'incident.pir_completed'`, e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pir_completed events = %d, want 1", n)
	}

	if _, err := e.problem.ResolveIncident(ctx, tk.Number); err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.ResolveIncident(ctx, tk.Number); !errors.Is(err, ErrState) {
		t.Fatalf("second resolve: %v, want ErrState", err)
	}
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM outbox_events
		WHERE tenant_id = $1 AND event_type = 'incident.resolved'`, e.tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("incident.resolved events = %d, want 1", n)
	}
}

func TestAlertDeduplicationAutoResolveAndPortalAffected(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	reqCtx := e.as("requester")

	// 1. Ingest firing alert -> opens a new incident ticket
	out1, err := e.problem.IngestAlert(ctx, AlertIngestInput{
		Fingerprint: "prom-db-cpu-high",
		Source:      "prometheus",
		Severity:    "critical",
		Title:       "DB CPU > 95%",
		Description: "Primary Postgres CPU saturated",
		Status:      "firing",
	})
	if err != nil {
		t.Fatalf("first IngestAlert: %v", err)
	}
	if out1.TicketID == "" || out1.TicketNumber == "" || out1.Occurrences != 1 || out1.Status != "firing" {
		t.Fatalf("expected new ticket created on first firing alert, got %+v", out1)
	}
	var createdEvents int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM outbox_events
		WHERE tenant_id = $1::uuid AND aggregate_id = $2 AND event_type = 'ticket.created'`,
		e.tenantID, out1.TicketID).Scan(&createdEvents); err != nil {
		t.Fatal(err)
	}
	if createdEvents != 1 {
		t.Fatalf("alert incident must be created through tickets.Service (ticket.created=%d)", createdEvents)
	}

	// 2. Duplicate firing alert with same fingerprint -> deduplicates onto same ticket
	out2, err := e.problem.IngestAlert(ctx, AlertIngestInput{
		Fingerprint: "prom-db-cpu-high",
		Source:      "prometheus",
		Severity:    "critical",
		Title:       "DB CPU > 95%",
		Description: "Still saturated",
		Status:      "firing",
	})
	if err != nil {
		t.Fatalf("second IngestAlert: %v", err)
	}
	if out2.TicketID != out1.TicketID || out2.Occurrences != 2 {
		t.Fatalf("expected deduplicated alert on same ticket with occurrences=2, got %+v", out2)
	}

	// 3. Acknowledge alert
	acked, err := e.problem.AcknowledgeAlert(ctx, "prom-db-cpu-high")
	if err != nil {
		t.Fatalf("AcknowledgeAlert: %v", err)
	}
	if acked.Status != "acknowledged" {
		t.Fatalf("expected acknowledged status, got %s", acked.Status)
	}

	// 4. Resolved signal -> auto-resolves linked incident ticket
	out3, err := e.problem.IngestAlert(ctx, AlertIngestInput{
		Fingerprint: "prom-db-cpu-high",
		Status:      "resolved",
	})
	if err != nil {
		t.Fatalf("resolved IngestAlert: %v", err)
	}
	if out3.Status != "resolved" {
		t.Fatalf("expected resolved alert status, got %+v", out3)
	}
	var tStatus string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status FROM tickets WHERE tenant_id = $1::uuid AND id = $2::uuid`,
		e.tenantID, out1.TicketID).Scan(&tStatus); err != nil {
		t.Fatalf("query ticket status: %v", err)
	}
	if tStatus != "resolved" {
		t.Fatalf("expected linked ticket to auto-resolve, got status=%s", tStatus)
	}

	// 5. Major incident portal banner + "I'm affected too" deflection
	majTk := e.ticket("agent", "VPN concentrator outage")
	if _, err := e.problem.Declare(ctx, DeclareInput{
		Ticket:   majTk.Number,
		Severity: "critical",
		Impact:   "Remote users cannot connect to corporate VPN",
	}); err != nil {
		t.Fatalf("Declare major incident: %v", err)
	}

	cnt1, err := e.problem.MarkIncidentAffected(reqCtx, majTk.Number)
	if err != nil {
		t.Fatalf("MarkIncidentAffected: %v", err)
	}
	if cnt1 != 1 {
		t.Fatalf("expected AffectedCount=1, got %d", cnt1)
	}
	// Clicking a second time by the same user is idempotent
	cnt2, err := e.problem.MarkIncidentAffected(reqCtx, majTk.Number)
	if err != nil {
		t.Fatalf("second MarkIncidentAffected: %v", err)
	}
	if cnt2 != 1 {
		t.Fatalf("expected idempotent AffectedCount=1, got %d", cnt2)
	}

	status, err := e.problem.PortalStatus(reqCtx)
	if err != nil {
		t.Fatalf("PortalStatus: %v", err)
	}
	if len(status.Incidents) != 1 || !status.Incidents[0].ViewerAffected || status.Incidents[0].AffectedCount != 1 {
		t.Fatalf("unexpected PortalStatus incidents: %+v", status.Incidents)
	}
}

func TestAlertFlapReopensRecentIncident(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	fire := AlertIngestInput{
		Fingerprint: "flap-cpu", Source: "prometheus", Severity: "high",
		Title: "CPU flap", Status: "firing",
	}
	first, err := e.problem.IngestAlert(ctx, fire)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.problem.IngestAlert(ctx, AlertIngestInput{Fingerprint: "flap-cpu", Status: "resolved"}); err != nil {
		t.Fatal(err)
	}
	again, err := e.problem.IngestAlert(ctx, fire)
	if err != nil {
		t.Fatal(err)
	}
	if again.TicketID != first.TicketID {
		t.Fatalf("flap created a new incident: first %s again %s", first.TicketID, again.TicketID)
	}
	if again.Occurrences < 2 {
		t.Fatalf("occurrences: %+v", again)
	}
	var category string
	var tickets int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT st.category,
		       (SELECT count(*) FROM tickets WHERE tenant_id = $1::uuid AND tags && ARRAY['auto-alert']::text[])
		FROM tickets t
		JOIN ticket_statuses st ON st.tenant_id = t.tenant_id AND st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		WHERE t.tenant_id = $1::uuid AND t.id = $2::uuid`,
		e.tenantID, first.TicketID).Scan(&category, &tickets); err != nil {
		t.Fatal(err)
	}
	if category != "open" || tickets != 1 {
		t.Fatalf("reopened category %q tickets %d", category, tickets)
	}
}

func TestAlertAuthzAndStateGuards(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	agent := e.as("agent")
	reqCtx := e.as("requester")

	// Requesters (tickets:create only) can neither forge, acknowledge, nor list alerts.
	var denied authz.ErrDenied
	if _, err := e.problem.IngestAlert(reqCtx, AlertIngestInput{Fingerprint: "forged", Status: "resolved"}); !errors.As(err, &denied) {
		t.Fatalf("requester IngestAlert: %v, want ErrDenied", err)
	}
	if _, err := e.problem.AcknowledgeAlert(reqCtx, "forged"); !errors.As(err, &denied) {
		t.Fatalf("requester AcknowledgeAlert: %v, want ErrDenied", err)
	}
	if _, err := e.problem.ListAlerts(reqCtx, ""); !errors.As(err, &denied) {
		t.Fatalf("requester ListAlerts: %v, want ErrDenied", err)
	}

	// Title bounds.
	if _, err := e.problem.IngestAlert(agent, AlertIngestInput{Fingerprint: "fp-short", Title: "ab"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short title: %v, want ErrInvalid", err)
	}
	if _, err := e.problem.IngestAlert(agent, AlertIngestInput{Fingerprint: "fp-long", Title: strings.Repeat("é", 301)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long title: %v, want ErrInvalid", err)
	}

	// Agents (problem:write) can ingest; resolved alerts cannot be re-acknowledged.
	if _, err := e.problem.IngestAlert(agent, AlertIngestInput{Fingerprint: "fp-ok", Title: "Disk full"}); err != nil {
		t.Fatalf("agent IngestAlert: %v", err)
	}
	if _, err := e.problem.IngestAlert(agent, AlertIngestInput{Fingerprint: "fp-ok", Status: "resolved"}); err != nil {
		t.Fatalf("resolve alert: %v", err)
	}
	if _, err := e.problem.AcknowledgeAlert(agent, "fp-ok"); !errors.Is(err, ErrState) {
		t.Fatalf("ack resolved alert: %v, want ErrState", err)
	}
	if _, err := e.problem.AcknowledgeAlert(agent, "no-such-alert"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ack missing alert: %v, want ErrNotFound", err)
	}

	// Resolved major incidents take no new "+1" bumps.
	tk := e.ticket("agent", "Email outage")
	if _, err := e.problem.Declare(admin, DeclareInput{Ticket: tk.Number, Severity: "high"}); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if _, err := e.problem.ResolveIncident(admin, tk.Number); err != nil {
		t.Fatalf("resolve incident: %v", err)
	}
	if _, err := e.problem.MarkIncidentAffected(reqCtx, tk.Number); !errors.Is(err, ErrState) {
		t.Fatalf("+1 on resolved incident: %v, want ErrState", err)
	}

	// Empty title updates are rejected; closed problems cannot take a known error.
	p, err := e.problem.Create(agent, CreateInput{Title: "Flaky DNS", Cause: "stale resolver cache"})
	if err != nil {
		t.Fatalf("create problem: %v", err)
	}
	blank := "   "
	if _, err := e.problem.Update(agent, p.ID, UpdateInput{Title: &blank}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank title update: %v, want ErrInvalid", err)
	}
	if _, err := e.problem.Transition(agent, p.ID, TransitionInput{To: "closed"}); err != nil {
		t.Fatalf("close problem: %v", err)
	}
	art := e.article("agent", "DNS workaround")
	if _, err := e.problem.AttachKnownError(agent, p.ID, art.ID); !errors.Is(err, ErrState) {
		t.Fatalf("attach known error to closed problem: %v, want ErrState", err)
	}
}

func TestUnknownRefsAreNotFoundAndReackIsIdempotent(t *testing.T) {
	e := newEnv(t)
	agent := e.as("agent")
	p, err := e.problem.Create(agent, CreateInput{Title: "Slow VPN"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := e.problem.LinkTicket(agent, p.ID, "INC-999999"); !errors.Is(err, ErrNotFound) || !errors.Is(err, repo.ErrTicketRef) {
		t.Fatalf("link unknown ticket: %v, want ErrNotFound wrapping ErrTicketRef", err)
	}
	if _, err := e.problem.AttachKnownError(agent, p.ID, "KB-999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attach unknown article: %v, want ErrNotFound", err)
	}
	if _, err := e.problem.Create(agent, CreateInput{Title: "x", Tickets: []string{"INC-999999"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("create with unknown ticket: %v, want ErrNotFound", err)
	}

	if _, err := e.problem.IngestAlert(agent, AlertIngestInput{Fingerprint: "fp-reack", Title: "CPU hot"}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	for i := 0; i < 2; i++ {
		al, err := e.problem.AcknowledgeAlert(agent, "fp-reack")
		if err != nil || al.Status != "acknowledged" {
			t.Fatalf("ack #%d: %v %+v", i+1, err, al.Status)
		}
	}
}
