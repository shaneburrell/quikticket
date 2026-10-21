package sla

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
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

// env is one isolated tenant wired the way the CLI wires production: tickets
// service with the SLA hook installed, so every test drives the real
// create→timer→transition path.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	sla      *Service
	tickets  *tickets.Service
	tenantID string
	users    map[string]string
	clk      *manualClock
}

// manualClock: deterministic stamps; claims still fire on the DB's own clock,
// which tests move by backdating tickets instead of freezing Postgres.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (m *manualClock) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.t
}
func (m *manualClock) Set(t time.Time) {
	m.mu.Lock()
	m.t = t
	m.mu.Unlock()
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'SLA') RETURNING id`,
		"sl"+suffix, "SLA "+suffix).Scan(&tenantID); err != nil {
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

	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	e.clk = &manualClock{t: time.Now()}
	e.sla = New(cfg, pool, logger, e.clk)
	e.tickets = tickets.New(cfg, pool, logger)
	e.tickets.SetSLA(e.sla)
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

func (e *env) mustExec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("exec: %v", err)
	}
}

// backdate slides a ticket's created_at into the past so timer due dates
// computed at creation become claimable by the tick's clock_timestamp().
func (e *env) backdate(ticketID string, d time.Duration) {
	e.mustExec(`UPDATE tickets SET created_at = created_at - $2::interval WHERE id = $1`,
		ticketID, d.String())
}

func (e *env) timers(ticketID string) []repo.SLATimerRow {
	e.t.Helper()
	rows, err := e.sla.repo(context.Background()).ListTicketTimers(context.Background(), e.tenantID, ticketID)
	if err != nil {
		e.t.Fatalf("timers: %v", err)
	}
	return rows
}

func (e *env) timerState(ticketID, kind string) repo.SLATimerRow {
	e.t.Helper()
	for _, t := range e.timers(ticketID) {
		if t.Kind == kind {
			return t
		}
	}
	e.t.Fatalf("no %s timer on %s", kind, ticketID)
	return repo.SLATimerRow{}
}

func (e *env) countSQL(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("count: %v", err)
	}
	return n
}

func (e *env) createTicket(ctx context.Context, in tickets.CreateInput) repo.Ticket {
	e.t.Helper()
	tkt, err := e.tickets.Create(ctx, in)
	if err != nil {
		e.t.Fatalf("create ticket: %v", err)
	}
	return tkt
}

func mustPolicy(t *testing.T, e *env, name string, in PolicyInput) {
	t.Helper()
	if _, err := e.sla.UpsertPolicy(e.as("admin"), name, in); err != nil {
		t.Fatalf("policy %s: %v", name, err)
	}
}

// --- tests ---------------------------------------------------------------------

// The Day-5 acceptance line: a business-hours policy must predict the exact
// due_at for a ticket, tick to tick, second to second.
func TestSLAPolicyPredictsExactDue(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	if _, err := e.sla.UpsertCalendar(ctx, "8x5", CalendarInput{
		Timezone: "UTC",
		Hours: json.RawMessage(`{"mon":[{"start":"08:00","end":"17:00"}],
			"tue":[{"start":"08:00","end":"17:00"}],"wed":[{"start":"08:00","end":"17:00"}],
			"thu":[{"start":"08:00","end":"17:00"}],"fri":[{"start":"08:00","end":"17:00"}]}`),
	}); err != nil {
		t.Fatalf("calendar: %v", err)
	}
	mustPolicy(t, e, "crit", PolicyInput{
		Sort:              10,
		Conditions:        json.RawMessage(`[{"field":"type","op":"eq","value":"incident"},{"field":"priority","op":"eq","value":"critical"}]`),
		Calendar:          "8x5",
		FirstResponseMins: iptr(60),
		ResolutionMins:    iptr(240),
		WarnPercent:       iptr(50),
	})

	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "VPN is down for everyone", Priority: "critical",
		RequesterID: e.users["requester"],
	})
	fr := e.timerState(req.ID, "first_response")
	res := e.timerState(req.ID, "resolution")

	cal, err := ParseCalendar("8x5", "UTC", json.RawMessage(`{"mon":[{"start":"08:00","end":"17:00"}],
		"tue":[{"start":"08:00","end":"17:00"}],"wed":[{"start":"08:00","end":"17:00"}],
		"thu":[{"start":"08:00","end":"17:00"}],"fri":[{"start":"08:00","end":"17:00"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := cal.Advance(req.CreatedAt, 60*60*1000); !fr.DueAt.Equal(want) {
		t.Fatalf("first_response due %v, want exact calendar advance %v", fr.DueAt, want)
	}
	if want := cal.Advance(req.CreatedAt, 4*60*60*1000); !res.DueAt.Equal(want) {
		t.Fatalf("resolution due %v, want %v", res.DueAt, want)
	}
	if fr.State != "running" || res.State != "running" {
		t.Fatalf("timers should start running: %s / %s", fr.State, res.State)
	}

	// A medium incident matches no policy: no timers, no fuss.
	quiet := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Printer jammed twice", Priority: "medium",
		RequesterID: e.users["requester"],
	})
	if got := e.timers(quiet.ID); len(got) != 0 {
		t.Fatalf("unmatched ticket must have no timers, got %d", len(got))
	}
}

func TestSLAPauseResumeIsExact(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "always", PolicyInput{
		Conditions:        json.RawMessage(`[{"field":"type","op":"eq","value":"incident"}]`),
		ResolutionMins:    iptr(240), // 4h, 24x7 (no calendar)
		FirstResponseMins: iptr(60),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "File server slow", Priority: "high",
		RequesterID: e.users["requester"],
	})
	agent := e.as("agent")

	// Start work: a staff transition is a response → first_response completes.
	if _, _, err := e.tickets.Transition(agent, req.Number, tickets.TransitionInput{To: "in_progress"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if s := e.timerState(req.ID, "first_response").State; s != "completed" {
		t.Fatalf("staff transition must complete first_response, state=%s", s)
	}

	// Pending pauses the resolution timer with a frozen remaining budget.
	if _, _, err := e.tickets.Transition(agent, req.Number, tickets.TransitionInput{To: "pending", Comment: "waiting on customer log export"}); err != nil {
		t.Fatalf("pending: %v", err)
	}
	paused := e.timerState(req.ID, "resolution")
	if paused.State != "paused" {
		t.Fatalf("pending must pause timers, state=%s", paused.State)
	}
	wantRem := time.Until(*paused.DueAt)
	if got := time.Duration(paused.RemainingMs) * time.Millisecond; durationAbs(got-wantRem) > 2*time.Second {
		t.Fatalf("frozen remaining %v not within 2s of live %v", got, wantRem)
	}
	if paused.PausedAt == nil {
		t.Fatal("paused_at must be stamped")
	}

	// Resume re-anchors: due lands the frozen budget after the resume instant.
	e.clk.Set(time.Now())
	if _, _, err := e.tickets.Transition(agent, req.Number, tickets.TransitionInput{To: "in_progress"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	back := e.timerState(req.ID, "resolution")
	if back.State != "running" {
		t.Fatalf("resume must restart the timer, state=%s", back.State)
	}
	delta := time.Until(*back.DueAt) - time.Duration(paused.RemainingMs)*time.Millisecond
	if durationAbs(delta) > 5*time.Second {
		t.Fatalf("re-anchored due off by %v (want ~0)", delta)
	}
}

func TestSLAWarnBreachAndEscalation(t *testing.T) {
	e := newEnv(t)
	e.mustExec(`INSERT INTO groups (tenant_id, name, strategy) VALUES ($1, 'Noc', 'manual')`, e.tenantID)
	e.mustExec(`INSERT INTO group_members (tenant_id, group_id, user_id, member_role)
		SELECT $1, id, $2, 'lead' FROM groups WHERE tenant_id = $1 AND name = 'Noc'`,
		e.tenantID, e.users["agent"])

	mustPolicy(t, e, "crit", PolicyInput{
		Conditions:        json.RawMessage(`[{"field":"priority","op":"eq","value":"critical"}]`),
		FirstResponseMins: iptr(60),
		ResolutionMins:    iptr(240),
		WarnPercent:       iptr(50),
		EscalatePriority:  "critical",
		EscalateGroup:     "Noc",
	})
	// warn-only timer: created 40min ago → warn_at is 10min past, due 20min out.
	warn := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Alert flapping", Priority: "critical",
		RequesterID: e.users["requester"],
	})
	e.backdate(warn.ID, 40*time.Minute)
	// breach-only timer: created 90min ago → due is 30min past.
	bad := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Payments fully down", Priority: "high",
		RequesterID: e.users["requester"],
	})
	// promote to critical inside its own policy so the escalation knobs apply
	if _, err := e.tickets.Update(e.as("agent"), bad.Number, tickets.UpdateInput{Priority: ptrStr("critical")}); err != nil {
		t.Fatalf("bump: %v", err)
	}
	e.backdate(bad.ID, 90*time.Minute)
	// re-anchor timers onto the backdated creation
	if _, err := e.sla.Recalc(e.as("admin")); err != nil {
		t.Fatalf("recalc: %v", err)
	}

	stamp := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	e.clk.Set(stamp)
	if err := e.sla.TickOnce(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	w := e.timerState(warn.ID, "first_response")
	if w.WarnedAt == nil || w.BreachedAt != nil {
		t.Fatalf("warn timer: warned=%v breached=%v (want warned, not breached)", w.WarnedAt, w.BreachedAt)
	}
	if !w.WarnedAt.Equal(stamp) {
		t.Fatalf("warn stamp must come from the injected clock: %v", w.WarnedAt)
	}
	// warning pass ran first and touched only the warnable timer
	if got := e.countSQL(`SELECT count(*) FROM sla_events WHERE tenant_id = $1 AND event = 'warned'`, e.tenantID); got != 1 {
		t.Fatalf("warn events = %d, want 1", got)
	}

	b := e.timerState(bad.ID, "first_response")
	if b.BreachedAt == nil {
		t.Fatal("overdue timer must be breached")
	}
	if !b.BreachedAt.Equal(stamp) {
		t.Fatalf("breach stamp must come from the injected clock: %v", b.BreachedAt)
	}
	// escalation applied: group reassigned
	var groupName string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT COALESCE(g.name, '') FROM tickets t LEFT JOIN groups g ON g.id = t.group_id WHERE t.id = $1`,
		bad.ID).Scan(&groupName); err != nil {
		t.Fatal(err)
	}
	if groupName != "Noc" {
		t.Fatalf("breach must escalate to group, got %q", groupName)
	}
	// one outbox event per breach + per warn, typed for the notify fan-out
	if got := e.countSQL(`SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'sla.breached'`, e.tenantID); got != 1 {
		t.Fatalf("sla.breached outbox = %d, want 1", got)
	}
	if got := e.countSQL(`SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'sla.warned'`, e.tenantID); got != 1 {
		t.Fatalf("sla.warned outbox = %d, want 1", got)
	}
	// idempotent: a second tick must not double-fire anything
	if err := e.sla.TickOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.countSQL(`SELECT count(*) FROM sla_events WHERE tenant_id = $1 AND event = 'breached'`, e.tenantID); got != 1 {
		t.Fatalf("repeated tick must not double-breach, got %d events", got)
	}
}

func TestSLAFirstFixSemantics(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "all", PolicyInput{
		Conditions:        json.RawMessage(`[{"field":"type","op":"eq","value":"service_request"}]`),
		FirstResponseMins: iptr(60),
		FirstFixMins:      iptr(120),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "service_request", Title: "Needs a monitor", Priority: "low",
		RequesterID: e.users["requester"],
	})
	agent, requester := e.as("agent"), e.as("requester")

	// staff answers the original ask: response AND fix complete together
	if _, err := e.tickets.AddComment(agent, req.Number, "Monitor ordered, arrives Friday", "", ""); err != nil {
		t.Fatalf("staff comment: %v", err)
	}
	if s := e.timerState(req.ID, "first_response").State; s != "completed" {
		t.Fatalf("first_response should complete, got %s", s)
	}
	if s := e.timerState(req.ID, "first_fix").State; s != "completed" {
		t.Fatalf("first_fix on the customer's latest word (the ask itself) should complete, got %s", s)
	}

	// customer replies again: first_fix re-arms a *new* need… v1 keeps one
	// timer per phase, so nothing reopens; but the customer's word alone must
	// never complete or pause anything on its own.
	if _, err := e.tickets.AddComment(requester, req.Number, "Thanks, also a dock?", "", ""); err != nil {
		t.Fatalf("requester comment: %v", err)
	}
	if s := e.timerState(req.ID, "first_fix").State; s != "completed" {
		t.Fatalf("completed timer must stay completed, got %s", s)
	}
}

func TestSLACompletionAndLateFlag(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "all", PolicyInput{
		Conditions:     json.RawMessage(`[{"field":"type","op":"eq","value":"service_request"}]`),
		ResolutionMins: iptr(30),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "service_request", Title: "New phone", Priority: "medium",
		RequesterID: e.users["requester"],
	})
	e.backdate(req.ID, 2*time.Hour)
	if _, err := e.sla.Recalc(e.as("admin")); err != nil {
		t.Fatalf("recalc: %v", err)
	}
	agent := e.as("agent")
	if _, _, err := e.tickets.Transition(agent, req.Number, tickets.TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	e.clk.Set(time.Now())
	if err := e.sla.TickOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.timerState(req.ID, "resolution").BreachedAt == nil {
		t.Fatal("resolution timer should be breached before completion")
	}
	e.clk.Set(time.Now().Add(time.Minute)) // finished well after the breach stamp
	if _, _, err := e.tickets.Transition(agent, req.Number, tickets.TransitionInput{
		To: "resolved", Comment: "Phone delivered and configured",
		Fields: map[string]any{"assignee_id": e.users["agent"]},
	}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	res := e.timerState(req.ID, "resolution")
	if res.State != "completed" {
		t.Fatalf("resolve must complete timers, got %s", res.State)
	}
	if !res.CompletedLate() {
		t.Fatal("completed after breach must be flagged late")
	}

	views, err := e.sla.TicketSLA(e.as("agent"), req.Number)
	if err != nil {
		t.Fatalf("TicketSLA: %v", err)
	}
	if len(views) != 1 || !views[0].Late {
		t.Fatalf("view must expose late flag: %+v", views)
	}
}

func TestSLAPriorityBumpStartsNewPolicy(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "crit", PolicyInput{
		Sort:              10,
		Conditions:        json.RawMessage(`[{"field":"priority","op":"eq","value":"critical"}]`),
		FirstResponseMins: iptr(15),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Laptop squeaks", Priority: "low",
		RequesterID: e.users["requester"],
	})
	if got := e.timers(req.ID); len(got) != 0 {
		t.Fatalf("low matches nothing, got %d timers", len(got))
	}
	if _, err := e.tickets.Update(e.as("agent"), req.Number, tickets.UpdateInput{Priority: ptrStr("critical")}); err != nil {
		t.Fatal(err)
	}
	fr := e.timerState(req.ID, "first_response")
	if fr.State != "running" {
		t.Fatalf("bumped ticket must gain the critical policy's timer, got %s", fr.State)
	}
	// re-anchored at the bump, not back at creation
	if time.Since(fr.AnchorAt) > time.Minute {
		t.Fatalf("late-matched timer should anchor at the event, anchored %v", fr.AnchorAt)
	}
	if _, err := e.tickets.Update(e.as("agent"), req.Number, tickets.UpdateInput{Priority: ptrStr("low")}); err != nil {
		t.Fatal(err)
	}
	if got := e.timers(req.ID); len(got) != 1 || got[0].State != "cancelled" {
		t.Fatalf("obsolete timer was not cancelled: %+v", got)
	}
}

func TestSLAWithdrawStopsTimers(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "requests", PolicyInput{
		Conditions:     json.RawMessage(`[{"field":"type","op":"eq","value":"service_request"}]`),
		ResolutionMins: iptr(120),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "service_request", Title: "Withdraw SLA request", Status: "awaiting_approval",
		RequesterID: e.users["requester"],
	})
	if _, err := e.tickets.Withdraw(e.as("requester"), req.Number, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	timer := e.timerState(req.ID, "resolution")
	if timer.State != "completed" {
		t.Fatalf("withdraw left SLA timer in %s", timer.State)
	}
}

func TestPolicyRejectsMalformedConditions(t *testing.T) {
	e := newEnv(t)
	if _, err := e.sla.UpsertPolicy(e.as("admin"), "bad-json", PolicyInput{
		Conditions: json.RawMessage(`{oops`), ResolutionMins: iptr(60),
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed policy conditions: %v, want ErrInvalid", err)
	}
}

func TestSLAPriorityEscalationSupersedesExistingPolicyAndRequesterReplyReopens(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "p1-crit", PolicyInput{
		Sort:              10,
		Conditions:        json.RawMessage(`[{"field":"priority","op":"eq","value":"critical"}]`),
		FirstResponseMins: iptr(15),
		ResolutionMins:    iptr(60),
	})
	mustPolicy(t, e, "p3-med", PolicyInput{
		Sort:              20,
		Conditions:        json.RawMessage(`[{"field":"priority","op":"eq","value":"medium"}]`),
		FirstResponseMins: iptr(120),
		ResolutionMins:    iptr(480),
	})

	reqCtx := e.as("requester")
	agentCtx := e.as("agent")

	tkt := e.createTicket(reqCtx, tickets.CreateInput{
		Type: "incident", Title: "Database slow", Priority: "medium",
		RequesterID: e.users["requester"],
	})
	resTimer := e.timerState(tkt.ID, "resolution")
	if resTimer.PolicyName != "p3-med" || resTimer.TargetMs != mins2ms(480) {
		t.Fatalf("expected initial p3-med timer (480m), got policy=%s target=%d", resTimer.PolicyName, resTimer.TargetMs)
	}

	// Escalating priority from medium -> critical must supersede active timers onto p1-crit.
	if _, err := e.tickets.Update(agentCtx, tkt.Number, tickets.UpdateInput{Priority: ptrStr("critical")}); err != nil {
		t.Fatalf("update priority: %v", err)
	}
	resTimer = e.timerState(tkt.ID, "resolution")
	if resTimer.PolicyName != "p1-crit" || resTimer.TargetMs != mins2ms(60) {
		t.Fatalf("expected superseded p1-crit timer (60m), got policy=%s target=%d", resTimer.PolicyName, resTimer.TargetMs)
	}

	// Move ticket to in_progress, then pending (waiting on customer) — SLA pauses.
	if _, _, err := e.tickets.Transition(agentCtx, tkt.Number, tickets.TransitionInput{
		To: "in_progress", Fields: map[string]any{"assignee_id": e.users["agent"]},
	}); err != nil {
		t.Fatalf("to in_progress: %v", err)
	}
	if _, _, err := e.tickets.Transition(agentCtx, tkt.Number, tickets.TransitionInput{
		To: "pending", Comment: "Need logs from customer",
	}); err != nil {
		t.Fatalf("to pending: %v", err)
	}
	if st := e.timerState(tkt.ID, "resolution").State; st != "paused" {
		t.Fatalf("expected resolution timer paused in pending, got %s", st)
	}

	// Requester replies publicly -> ticket automatically transitions back to in_progress and SLA resumes!
	if _, err := e.tickets.AddComment(reqCtx, tkt.Number, "Here are the logs you asked for", "public", "comment"); err != nil {
		t.Fatalf("requester reply: %v", err)
	}
	updated, err := e.tickets.Get(agentCtx, tkt.Number)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "in_progress" {
		t.Fatalf("requester reply on pending must auto-reopen to in_progress, got %s", updated.Status)
	}
	if st := e.timerState(tkt.ID, "resolution").State; st != "running" {
		t.Fatalf("expected resolution timer resumed after requester reply, got %s", st)
	}
}

func TestSLAReportAndAuthz(t *testing.T) {
	e := newEnv(t)
	mustPolicy(t, e, "all", PolicyInput{
		Conditions:        json.RawMessage(`[]`),
		FirstResponseMins: iptr(30),
	})
	req := e.createTicket(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Sso loop", Priority: "high",
		RequesterID: e.users["requester"],
	})
	e.backdate(req.ID, time.Hour)
	if _, err := e.sla.Recalc(e.as("admin")); err != nil {
		t.Fatal(err)
	}
	if err := e.sla.TickOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	rep, err := e.sla.Report(e.as("manager"), 7)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if rep.OpenBreached < 1 {
		t.Fatalf("breached timer must show up: %+v", rep)
	}
	if len(rep.TopReasons) == 0 || rep.TopReasons[0].Policy != "all" {
		t.Fatalf("breach reasons by policy missing: %+v", rep.TopReasons)
	}

	// requesters may not read the SLA shop
	if _, err := e.sla.ListPolicies(e.as("requester")); err == nil {
		t.Fatal("requester must not list policies")
	} else if !errors.As(err, &authz.ErrDenied{}) {
		t.Fatalf("want denial, got %v", err)
	}
	// agents read but never write policies
	if _, err := e.sla.ListPolicies(e.as("agent")); err != nil {
		t.Fatalf("agent should read policies: %v", err)
	}
	if _, err := e.sla.UpsertPolicy(e.as("agent"), "rogue", PolicyInput{FirstResponseMins: iptr(1)}); err == nil {
		t.Fatal("agent must not write policies")
	}
}

// --- helpers ---------------------------------------------------------------------

func durationAbs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func ptrStr(s string) *string { return &s }

func iptr(v int) *int { return &v }

// Junk-id deletes mirror absent-uuid deletes: not-found, not 500.
func TestJunkIDDeletesAreNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	for _, id := range []string{"no-such", "01a135ee-0000-7000-8000-000000000000"} {
		if err := e.sla.DeleteCalendar(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("DeleteCalendar(%q): %v, want ErrNotFound", id, err)
		}
		if err := e.sla.DeletePolicy(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("DeletePolicy(%q): %v, want ErrNotFound", id, err)
		}
	}
}
