package change

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// env is one isolated tenant with change management wired the way the CLI
// wires production, plus the CMDB service (changes hang off CIs) for fixtures.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	change   *Service
	cmdb     *cmdb.Service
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'CHG') RETURNING id`,
		"ch"+suffix, "Change "+suffix).Scan(&tenantID); err != nil {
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

	e.change = New(cfg, pool, logger)
	e.cmdb = cmdb.New(cfg, pool, logger)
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

func sptr(s string) *string { return &s }

// ciCI seeds one CI type and a CI, returning the CI name.
func (e *env) ciCI(t *testing.T, name, ctype, class, crit string) string {
	t.Helper()
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, ctype, cmdb.TypeInput{Class: class}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, name, cmdb.CIInput{Type: ctype, Criticality: sptr(crit)}); err != nil {
		t.Fatal(err)
	}
	return name
}

// submit creates then submits in one step, like every real intake flow.
func (e *env) submit(ctx context.Context, in CreateInput) (repo.Change, error) {
	e.t.Helper()
	c, err := e.change.Create(ctx, in)
	if err != nil {
		return c, err
	}
	return e.change.Submit(ctx, c.Number)
}

func fullPlans(in CreateInput) CreateInput {
	in.ImplPlan = "step one, step two"
	in.BackoutPlan = "undo it"
	return in
}

// openWindow is a short schedule that contains the current time and stays
// under the 30-minute standard-model cap used by the pre-approval tests.
func openWindow() (time.Time, time.Time) {
	start := time.Now().UTC().Add(-time.Minute)
	return start, start.Add(20 * time.Minute)
}

// --- tests ---------------------------------------------------------------------

// The Day-7 acceptance line, part one: a normal change on a critical CI needs
// two approvals — the service owner first (named user via the business
// service), then a manager. Sequential: step 2 wakes only after step 1.
func TestNormalChangeTwoApprovals(t *testing.T) {
	e := newEnv(t)
	ciName := e.ciCI(t, "portal-ci", "Service", "service", "critical")
	ctx := e.as("admin")
	// make the admin the service owner of the CI, so step 1 names them
	e.mustExec(`UPDATE configuration_items SET owner_id = $2 WHERE tenant_id = $1 AND name = $3`,
		e.tenantID, e.users["admin"], ciName)

	start, end := openWindow()
	// The agent creates and submits. The admin stays the CI owner, so step 1
	// still names them and the submitter is not that owner.
	c, err := e.change.Create(e.as("agent"), fullPlans(CreateInput{
		ShortDescription: "Big portal release", CI: ciName, Impact: "critical",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.State != "draft" || c.Kind != "normal" {
		t.Fatalf("fresh change: %+v", c)
	}
	// plans present → submit straight works (draft auto-moves through assess).
	// The agent submits: had the admin (also the service owner) submitted, the
	// self-approval guard would skip step 1 — tested separately.
	c, err = e.change.Submit(e.as("agent"), c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != "approve" {
		t.Fatalf("after submit: %+v", c)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.State != "pending" || len(req.Steps) != 2 {
		t.Fatalf("approval: %+v", req)
	}
	if req.Steps[0].ApproverKind != "user" || req.Steps[0].ApproverRef != e.users["admin"] {
		t.Fatalf("step 1 must be the service owner: %+v", req.Steps[0])
	}
	if req.Steps[1].ApproverKind != "role" || req.Steps[1].ApproverRef != "manager" ||
		req.Steps[1].State != "waiting" {
		t.Fatalf("step 2 must be manager-and-waiting: %+v", req.Steps[1])
	}

	// a wrong candidate cannot decide step 1 (manager is NOT the step-1 person)
	if _, _, err := e.change.Decide(e.as("manager"), c.Number, true, "wrong seat"); !errors.Is(err, repo.ErrNotCandidate) {
		t.Fatalf("non-candidate approve: %v", err)
	}

	if _, outcome, err := e.change.Decide(ctx, c.Number, true, "owner ok"); err != nil || outcome != "pending" {
		t.Fatalf("owner approve: %v %s", err, outcome)
	}
	// step 1 approved → step 2 active, manager can decide now
	if _, outcome, err := e.change.Decide(e.as("manager"), c.Number, true, "CAB ok"); err != nil || outcome != "approved" {
		t.Fatalf("manager approve: %v %s", err, outcome)
	}
	// approved → implement is allowed (needs change:implement, manager has it)
	if _, err := e.change.Transition(e.as("manager"), c.Number, TransitionInput{To: "implement"}); err != nil {
		t.Fatalf("implement after approval: %v", err)
	}
}

// Part two of acceptance: rejection vetoes the whole request and the change
// drops back to assess for rework.
func TestVetoReturnsToAssess(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(ctx, fullPlans(CreateInput{
		ShortDescription: "High risk migration", Risk: "high",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := e.change.Decide(e.as("manager"), c.Number, false, "window too tight"); err != nil || outcome != "rejected" {
		t.Fatalf("reject: %v %s", err, outcome)
	}
	got, err := e.change.Get(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "assess" {
		t.Fatalf("rejected change should be in assess: %+v", got)
	}
	// guards: implement is still refused from assess; a fresh submit is possible
	if _, err := e.change.Transition(e.as("manager"), c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrState) {
		t.Fatalf("assess must not implement: %v", err)
	}
	if _, err := e.change.Submit(ctx, c.Number); err != nil {
		t.Fatalf("resubmit after rejection: %v", err)
	}
}

// The self-approval guard: when the requester is the only candidate on a step,
// that step skips itself — a lone-manager tenant still gets real quorum math.
func TestSelfApprovalAutoSkips(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("manager") // manager submits a low-risk change → sole "agent"?? no:
	// low risk → peer review by role agent; the agent user is not the requester,
	// so make the step's role resolve to the requester only: medium path uses
	// manager role with manager as the only member — this tenant has exactly one.
	start, end := openWindow()
	c, err := e.change.Create(ctx, fullPlans(CreateInput{
		ShortDescription: "Rotate a TLS cert", Risk: "moderate", Impact: "high",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatal(err)
	}
	_ = ctx
	c, err = e.change.Submit(e.as("manager"), c.Number)
	if err != nil {
		t.Fatal(err)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	// risk moderate + impact high → one manager step; the manager IS the
	// requester and the tenant's only manager → skipped, request approved.
	if req.State != "approved" || c.State != "approve" {
		t.Fatalf("auto-skip failed: req=%+v change=%+v", req, c)
	}
	if req.Steps[0].State != "skipped" {
		t.Fatalf("step should be skipped: %+v", req.Steps[0])
	}
	if _, err := e.change.Transition(e.as("manager"), c.Number, TransitionInput{To: "implement"}); err != nil {
		t.Fatalf("auto-approved must implement: %v", err)
	}
}

// Emergency fast path: one manager step due in two hours, no owner step even
// on a critical CI.
func TestEmergencyFastPath(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	c, err := e.change.Create(ctx, fullPlans(CreateInput{
		ShortDescription: "Flood in the datacenter", Kind: "emergency", Impact: "critical",
	}))
	if err != nil {
		t.Fatal(err)
	}
	c, err = e.change.Submit(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Steps) != 1 || req.Steps[0].ApproverRef != "manager" {
		t.Fatalf("emergency plan: %+v", req.Steps)
	}
	if req.Steps[0].DueAt == nil {
		t.Fatal("emergency step must carry a due time")
	}
	window := time.Until(*req.Steps[0].DueAt)
	if window < 100*time.Minute || window > 130*time.Minute {
		t.Fatalf("emergency due window = %v, want ≈2h", window)
	}
	if _, outcome, err := e.change.Decide(e.as("manager"), c.Number, true, "go"); err != nil || outcome != "approved" {
		t.Fatalf("emergency approve: %v %s", err, outcome)
	}
}

// Standard changes through a pre-approved model skip approvals entirely — and
// the risk cap protects the template from scope creep.
func TestStandardModelPreApproval(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	if _, err := e.change.UpsertModel(admin, "Restart svc", ModelInput{
		RiskCap: "low", MaxDurMins: 30, ImplPlan: "restart", BackoutPlan: "restart again"}); err != nil {
		t.Fatal(err)
	}
	start, end := openWindow()
	c, err := e.change.Create(admin, CreateInput{
		ShortDescription: "Weekly restart", Kind: "standard", Model: "Restart svc",
		Risk: "low", ScheduledStart: &start, ScheduledEnd: &end,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tasks) == 0 {
		t.Fatal("model tasks should copy onto the change")
	}
	c, err = e.change.Submit(admin, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != "approve" {
		t.Fatalf("pre-approved standard should land in approve: %+v", c)
	}
	if _, err := e.change.Approvals(admin, c.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no approval request expected, got %v", err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "implement"}); err != nil {
		t.Fatalf("pre-approved must implement without approvals: %v", err)
	}
	// risk cap: a high-risk change may not hide in a low-risk template
	if _, err := e.change.Create(admin, CreateInput{
		ShortDescription: "Sneaky", Kind: "standard", Model: "Restart svc", Risk: "high",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("risk cap: want ErrInvalid, got %v", err)
	}
}

// Without plans submit refuses; without approval implement refuses; closing
// without the post-implementation review refuses.
func TestGuards(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	naked, err := e.change.Create(ctx, CreateInput{ShortDescription: "No plans"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Submit(ctx, naked.Number); !errors.Is(err, ErrGuard) {
		t.Fatalf("submit without plans: %v", err)
	}
	c, err := e.change.Create(ctx, CreateInput{ShortDescription: "Legal lifecycle"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(ctx, c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrState) {
		t.Fatalf("draft→implement: want ErrState, got %v", err)
	}
	// an approved change implements only inside its schedule window
	start, end := openWindow()
	c2, err := e.submit(e.as("manager"), fullPlans(CreateInput{
		ShortDescription: "Quick fix", Risk: "low", Impact: "low",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatal(err)
	}
	_ = c
	// low risk → agent peer review step; approve as the agent
	if _, outcome, err := e.change.Decide(e.as("agent"), c2.Number, true, ""); err != nil || outcome != "approved" {
		t.Fatalf("agent review: %v %s", err, outcome)
	}
	if _, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "implement"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "verify"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "review"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "closed"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("close without PIR: %v", err)
	}
	closed, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "closed", Notes: "smooth, no follow-ups"})
	if err != nil {
		t.Fatal(err)
	}
	if closed.State != "closed" || closed.ClosedAt == nil {
		t.Fatalf("close stamp: %+v", closed)
	}
}

// Conflict detection: a change scheduled over a maintenance window that scopes
// a host one dependency hop away must be flagged on the schedule transition.
func TestScheduleConflictWithWindow(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	e.ciCI(t, "pg", "Database", "database", "critical")
	e.ciCI(t, "pg-host", "Server", "hardware", "critical")
	if _, err := e.cmdb.AddRelationship(ctx, cmdb.RelationshipInput{
		Source: "pg", Relation: "runs_on", Target: "pg-host",
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(24 * time.Hour)
	end := start.Add(2 * time.Hour)
	if _, err := e.cmdb.UpsertWindow(ctx, "host patch", cmdb.WindowInput{
		StartAt: start, EndAt: end, CIs: []string{"pg-host"},
	}); err != nil {
		t.Fatal(err)
	}

	c, err := e.change.Create(ctx, CreateInput{ShortDescription: "Rewal the db", CI: "pg"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(ctx, c.Number, TransitionInput{To: "assess"}); err != nil {
		t.Fatal(err)
	}
	out, err := e.change.Transition(ctx, c.Number, TransitionInput{To: "schedule", ScheduledStart: &start, ScheduledEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if out.State != "schedule" {
		t.Fatalf("state %+v", out)
	}
	var report repo.ChangeConflict
	if err := json.Unmarshal(out.Conflicts, &report); err != nil {
		t.Fatalf("conflict_report=%s err=%v", out.Conflicts, err)
	}
	if len(report.Windows) != 1 || report.Windows[0].Name != "host patch" || report.Windows[0].SharesCI != "pg-host" {
		t.Fatalf("conflicts = %+v, want the host patch window via pg-host", report)
	}
	// the live re-scan agrees with the stored snapshot
	live, err := e.change.Conflicts(ctx, c.Number)
	if err != nil || len(live.Windows) != 1 {
		t.Fatalf("live conflicts: %v %+v", err, live)
	}
	// overlapping-change detection: a second change on the same CI in the same window
	c2, err := e.change.Create(ctx, CreateInput{ShortDescription: "Also on the db", CI: "pg",
		ScheduledStart: &start, ScheduledEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(ctx, c2.Number, TransitionInput{To: "assess"}); err != nil {
		t.Fatal(err)
	}
	out2, err := e.change.Transition(ctx, c2.Number, TransitionInput{To: "schedule", ScheduledStart: &start, ScheduledEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	var rep2 repo.ChangeConflict
	_ = json.Unmarshal(out2.Conflicts, &rep2)
	if len(rep2.Overlapping) != 1 || rep2.Overlapping[0].Number != c.Number {
		t.Fatalf("overlapping changes = %+v, want %s", rep2.Overlapping, c.Number)
	}
}

// Cancellation voids open approvals so a dead change cannot be approved later.
func TestCancelVoidsApprovals(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(ctx, fullPlans(CreateInput{ShortDescription: "Abandoned", Risk: "high"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(ctx, c.Number, TransitionInput{To: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.State != "cancelled" {
		t.Fatalf("cancel must void the request: %+v", req)
	}
	if _, _, err := e.change.Decide(e.as("manager"), c.Number, true, "sneak"); err == nil {
		t.Fatal("deciding a cancelled request must fail")
	}
}

// Audit trail records create/submit/decisions so the CAB can reconstruct the
// whole paper trail.
func TestAuditTrail(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(e.as("manager"), fullPlans(CreateInput{ShortDescription: "Audited", Risk: "low", Impact: "low"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), c.Number, true, "lgtm"); err != nil {
		t.Fatal(err)
	}
	rows, err := e.change.Audit(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"created": false, "submitted": false, "approved": false}
	for _, r := range rows {
		if _, ok := want[r.Action]; ok {
			want[r.Action] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("audit missing %q: %+v", k, rows)
		}
	}
}

// The escalation tick moves a stale step up the ladder, exactly once, and a
// user step becomes the escalate_role.
func TestEscalationTick(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	// a user step on the manager (as service-owner proxy) whose clock we can
	// wind on: submit a high-impact change so step 1 names admin as owner.
	e.mustExec(`UPDATE configuration_items SET owner_id = $1 WHERE tenant_id = $1`, e.users["admin"])
	// no CI → owner step falls back to role manager; force due time to the past
	c, err := e.submit(ctx, fullPlans(CreateInput{ShortDescription: "Nobody looked", Impact: "critical"}))
	if err != nil {
		t.Fatal(err)
	}
	e.mustExec(`UPDATE approval_steps SET due_at = clock_timestamp() - interval '1 hour'
		WHERE tenant_id = $1 AND state = 'active'`, e.tenantID)
	if err := e.change.TickOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.Steps[0].ApproverRef != "admin" || req.Steps[0].EscalatedAt == nil {
		t.Fatalf("role step manager should escalate to admin: %+v", req.Steps[0])
	}
	// second tick must not double-escalate
	if err := e.change.TickOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	req2, _ := e.change.Approvals(ctx, c.Number)
	if req2.Steps[0].ApproverRef != "admin" {
		t.Fatalf("re-escalated: %+v", req2.Steps[0])
	}
}

func TestChangeAuthz(t *testing.T) {
	e := newEnv(t)
	// requester: no change surface
	var denied authz.ErrDenied
	if err := func() error {
		_, err := e.change.Create(e.as("requester"), CreateInput{ShortDescription: "x"})
		return err
	}(); !errors.As(err, &denied) {
		t.Fatalf("requester create: want denial, got %v", err)
	}
	// agent may create and search but not manage models (ChangeApprove territory)
	if _, err := e.change.Create(e.as("agent"), CreateInput{ShortDescription: "agent can"}); err != nil {
		t.Fatalf("agent create: %v", err)
	}
	var denied2 authz.ErrDenied
	if err := e.change.UpsertModel2(e.as("agent"), "nope"); !errors.As(err, &denied2) {
		t.Fatalf("agent model write: want denial, got %v", err)
	}
}

// UpsertModel2 is a tiny shim so the test can capture the typed denial.
func (s *Service) UpsertModel2(ctx context.Context, name string) error {
	_, err := s.UpsertModel(ctx, name, ModelInput{})
	return err
}

// pending approvals returns the caller's open steps with the change subject.
func TestMyApprovals(t *testing.T) {
	e := newEnv(t)
	c, err := e.submit(e.as("admin"), fullPlans(CreateInput{ShortDescription: "Needs a manager", Impact: "critical"}))
	if err != nil {
		t.Fatal(err)
	}
	items, err := e.change.MyApprovals(e.as("manager"))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Subject != c.Number+": Needs a manager" {
		t.Fatalf("my approvals: %+v", items)
	}
	if none, _ := e.change.MyApprovals(e.as("requester")); len(none) != 0 {
		t.Fatalf("requester has no approvals: %+v", none)
	}
}

// Risk, impact, and both plans freeze while a request is pending or approved.
// approvalPlan ran at Submit; a later edit must not rewrite the paper the CAB
// is voting on. Description stays editable.
func TestApprovalFreezesRiskAndPlans(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(ctx, fullPlans(CreateInput{
		ShortDescription: "frozen paper", Risk: "low", Impact: "low",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.State != "approve" {
		t.Fatalf("submit: %+v", c)
	}
	pending := []UpdateInput{
		{Risk: sptr("high")},
		{Impact: sptr("critical")},
		{ImplPlan: sptr("")},
		{BackoutPlan: sptr("")},
	}
	for _, in := range pending {
		if _, err := e.change.Update(ctx, c.Number, in); !errors.Is(err, ErrState) {
			t.Fatalf("edit while pending %+v: %v", in, err)
		}
	}
	if _, err := e.change.Update(ctx, c.Number, UpdateInput{Description: sptr("still editable")}); err != nil {
		t.Fatalf("description while pending: %v", err)
	}
	if _, outcome, err := e.change.Decide(e.as("agent"), c.Number, true, "ok"); err != nil || outcome != "approved" {
		t.Fatalf("agent approve: %v %s", err, outcome)
	}
	if _, err := e.change.Update(ctx, c.Number, UpdateInput{Risk: sptr("high")}); !errors.Is(err, ErrState) {
		t.Fatalf("risk edit while approved: %v", err)
	}
	if _, err := e.change.Update(ctx, c.Number, UpdateInput{ImplPlan: sptr("rewritten")}); !errors.Is(err, ErrState) {
		t.Fatalf("plan edit while approved: %v", err)
	}
	// Scheduling keeps the approved request (only a pending row is voided),
	// so the paper stays frozen in schedule too.
	start := time.Now().UTC().Add(48 * time.Hour)
	end := start.Add(time.Hour)
	sched, err := e.change.Transition(ctx, c.Number, TransitionInput{
		To: "schedule", ScheduledStart: &start, ScheduledEnd: &end,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sched.State != "schedule" {
		t.Fatalf("schedule: %s", sched.State)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil || req.State != "approved" {
		t.Fatalf("approved request must survive schedule: %v %+v", err, req)
	}
	if _, err := e.change.Update(ctx, c.Number, UpdateInput{Risk: sptr("moderate"), BackoutPlan: sptr("nope")}); !errors.Is(err, ErrState) {
		t.Fatalf("risk/plan edit in schedule with an approved request: %v", err)
	}
	got, err := e.change.Get(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.Risk != "low" || got.Impact != "low" || got.ImplPlan != "step one, step two" || got.BackoutPlan != "undo it" {
		t.Fatalf("frozen fields changed: %+v", got)
	}
	if got.Description != "still editable" {
		t.Fatalf("description: %q", got.Description)
	}
}

// An approved request used to be enough to implement, so a blank plan slipped
// through. Empty and whitespace plans are a guard even when the latest
// request is approved. A pre-approved standard change has no request, so
// Update can clear the plans — implement must still refuse.
func TestEmptyPlanBlocksImplement(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	if _, err := e.change.UpsertModel(admin, "Restart svc", ModelInput{
		RiskCap: "low", ImplPlan: "restart", BackoutPlan: "restart again",
	}); err != nil {
		t.Fatal(err)
	}
	c, err := e.change.Create(admin, CreateInput{
		ShortDescription: "Weekly restart", Kind: "standard", Model: "Restart svc", Risk: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err = e.change.Submit(admin, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Update(admin, c.Number, UpdateInput{ImplPlan: sptr("")}); err != nil {
		t.Fatalf("clear implementation plan: %v", err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("empty implementation_plan: %v", err)
	}
	if _, err := e.change.Update(admin, c.Number, UpdateInput{ImplPlan: sptr("do it"), BackoutPlan: sptr("")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("empty backout_plan: %v", err)
	}
	if _, err := e.change.Update(admin, c.Number, UpdateInput{BackoutPlan: sptr("   ")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("whitespace backout_plan: %v", err)
	}
	got, err := e.change.Get(admin, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "approve" {
		t.Fatalf("refused implement must leave the change in approve, got %s", got.State)
	}

	c2, err := e.submit(e.as("manager"), fullPlans(CreateInput{
		ShortDescription: "Approved then blanked", Risk: "low", Impact: "low",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := e.change.Decide(e.as("agent"), c2.Number, true, "ok"); err != nil || outcome != "approved" {
		t.Fatalf("approve: %v %s", err, outcome)
	}
	e.mustExec(`UPDATE changes SET implementation_plan = '' WHERE tenant_id = $1 AND id = $2::uuid`, e.tenantID, c2.ID)
	if _, err := e.change.Transition(e.as("manager"), c2.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("approved change with empty plan: %v", err)
	}
	got, err = e.change.Get(admin, c2.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "approve" {
		t.Fatalf("empty plan must not implement, state %s", got.State)
	}
}

// approve → schedule (and assess) voids the open CAB request. A later
// rejection must not pull the change back to assess.
func TestLeavingApproveVoidsRequest(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(ctx, fullPlans(CreateInput{
		ShortDescription: "reschedule", Risk: "high", Impact: "high",
	}))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(48 * time.Hour)
	end := start.Add(time.Hour)
	out, err := e.change.Transition(ctx, c.Number, TransitionInput{
		To: "schedule", ScheduledStart: &start, ScheduledEnd: &end,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.State != "schedule" {
		t.Fatalf("state %s", out.State)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.State != "cancelled" {
		t.Fatalf("approve→schedule must cancel the open request: %+v", req)
	}
	if _, _, err := e.change.Decide(e.as("manager"), c.Number, false, "too late"); !errors.Is(err, ErrState) {
		t.Fatalf("decide after schedule: %v", err)
	}
	got, err := e.change.Get(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "schedule" {
		t.Fatalf("rejection yanked a rescheduled change to %s", got.State)
	}
	// The pending request is gone, so risk and plans are editable again.
	if _, err := e.change.Update(ctx, c.Number, UpdateInput{Risk: sptr("low"), ImplPlan: sptr("revised")}); err != nil {
		t.Fatalf("plans editable once the request is cancelled: %v", err)
	}

	c2, err := e.submit(ctx, fullPlans(CreateInput{
		ShortDescription: "back to assess", Risk: "high", Impact: "high",
	}))
	if err != nil {
		t.Fatal(err)
	}
	out, err = e.change.Transition(ctx, c2.Number, TransitionInput{To: "assess"})
	if err != nil {
		t.Fatal(err)
	}
	if out.State != "assess" {
		t.Fatalf("state %s", out.State)
	}
	req, err = e.change.Approvals(ctx, c2.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.State != "cancelled" {
		t.Fatalf("approve→assess must cancel the open request: %+v", req)
	}
	if _, _, err := e.change.Decide(e.as("manager"), c2.Number, false, "no"); !errors.Is(err, ErrState) {
		t.Fatalf("decide after assess: %v", err)
	}
	got, err = e.change.Get(ctx, c2.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "assess" {
		t.Fatalf("decide moved the change to %s", got.State)
	}
}

// Decide applies only in approve. A change that left approve with its request
// still pending (the reschedule bug) must return ErrState and stay put —
// a rejection must not yank it back to assess or record the veto.
func TestDecideRequiresApprove(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.submit(ctx, fullPlans(CreateInput{
		ShortDescription: "still in cab", Risk: "high", Impact: "high",
	}))
	if err != nil {
		t.Fatal(err)
	}
	e.mustExec(`UPDATE changes SET state = 'schedule' WHERE tenant_id = $1 AND id = $2::uuid`, e.tenantID, c.ID)
	if _, _, err := e.change.Decide(e.as("manager"), c.Number, false, "no"); !errors.Is(err, ErrState) {
		t.Fatalf("decide off approve: %v", err)
	}
	got, err := e.change.Get(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "schedule" {
		t.Fatalf("rejection yanked state to %s", got.State)
	}
	req, err := e.change.Approvals(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if req.State != "pending" {
		t.Fatalf("decide off approve must not record a decision, request=%s", req.State)
	}
}

// UpdateChange matches the state the caller read. A stale from-state affects
// zero rows (ErrChangeConflict → ErrState) instead of overwriting the row.
// Transition, Submit, and Update take LockChange first so two writers cannot
// both pass the in-memory check; the predicate is the backstop.
func TestStaleFromStateIsConflict(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.change.Create(ctx, fullPlans(CreateInput{ShortDescription: "stale write"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(ctx, c.Number, TransitionInput{To: "assess"}); err != nil {
		t.Fatal(err)
	}
	_, err = repo.NewChange(e.pool).UpdateChange(ctx, e.tenantID, c.ID, "draft", map[string]any{"description": "lost"})
	if !errors.Is(err, repo.ErrChangeConflict) {
		t.Fatalf("stale from-state: got %v, want ErrChangeConflict", err)
	}
	got, err := e.change.Get(ctx, c.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "assess" || got.Description == "lost" {
		t.Fatalf("stale write applied: %+v", got)
	}
}

// Junk (non-UUID) ids used to detonate the repos' uuid casts: DELETE model/
// release answered 500 where an absent uuid answered 404.
func TestJunkIDDeletesAreNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("manager")
	for _, id := range []string{"no-such", "01a135ee-0000-7000-8000-000000000000"} {
		if err := e.change.DeleteModel(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("DeleteModel(%q): %v, want ErrNotFound", id, err)
		}
		if err := e.change.DeleteRelease(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("DeleteRelease(%q): %v, want ErrNotFound", id, err)
		}
	}
}

func TestFreezeWindowBlocksNormalChangeButAllowsEmergency(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	mgr := e.as("manager")

	winStart := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	winEnd := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	fw, err := e.change.UpsertFreeze(mgr, FreezeInput{
		Name:        "Holiday Freeze",
		Reason:      "Year-end peak retail freeze",
		StartsAt:    winStart,
		EndsAt:      winEnd,
		Enforcement: "block",
	})
	if err != nil {
		t.Fatalf("UpsertFreeze: %v", err)
	}

	chgStart := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	chgEnd := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// 1. Normal change inside freeze window cannot even be submitted
	normalChg, err := e.change.Create(admin, fullPlans(CreateInput{
		ShortDescription: "Routine schema migration",
		Kind:             "normal",
		Risk:             "low",
		Impact:           "low",
		ScheduledStart:   &chgStart,
		ScheduledEnd:     &chgEnd,
	}))
	if err != nil {
		t.Fatalf("create normal change: %v", err)
	}
	if _, err := e.change.Submit(admin, normalChg.Number); !errors.Is(err, ErrGuard) {
		t.Fatalf("expected ErrGuard when submitting normal change inside block freeze window, got %v", err)
	}

	// 2. Emergency change inside freeze window is permitted to schedule/implement
	emergChg, err := e.submit(admin, fullPlans(CreateInput{
		ShortDescription: "Emergency security hotfix",
		Kind:             "emergency",
		Risk:             "high",
		Impact:           "high",
		ScheduledStart:   &chgStart,
		ScheduledEnd:     &chgEnd,
	}))
	if err != nil {
		t.Fatalf("submit emergency change: %v", err)
	}
	if _, _, err := e.change.Decide(mgr, emergChg.Number, true, "ecab go"); err != nil {
		t.Fatalf("approve emergency change: %v", err)
	}
	if _, err := e.change.Transition(admin, emergChg.Number, TransitionInput{To: "schedule"}); err != nil {
		t.Fatalf("emergency change should bypass block freeze window, got %v", err)
	}

	// Clean up freeze window and verify normal change can now schedule
	if err := e.change.DeleteFreeze(mgr, fw.ID); err != nil {
		t.Fatalf("DeleteFreeze: %v", err)
	}
	if _, err := e.change.Submit(admin, normalChg.Number); err != nil {
		t.Fatalf("normal change should submit after freeze window deleted: %v", err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), normalChg.Number, true, "ok"); err != nil {
		t.Fatalf("approve normal change: %v", err)
	}
	if _, err := e.change.Transition(admin, normalChg.Number, TransitionInput{To: "schedule"}); err != nil {
		t.Fatalf("normal change should schedule after freeze window deleted: %v", err)
	}
}

// A freeze declared after scheduling blocks implement and rescheduling into it.
func TestLateFreezeBlocksImplementAndReschedule(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	mgr := e.as("manager")

	start := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	c, err := e.submit(admin, fullPlans(CreateInput{
		ShortDescription: "Patch web tier", Risk: "low", Impact: "low",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), c.Number, true, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "schedule"}); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if _, err := e.change.UpsertFreeze(mgr, FreezeInput{
		Name: "Audit freeze", StartsAt: start.Add(-time.Hour), EndsAt: start.Add(48 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertFreeze: %v", err)
	}
	// Rescheduling a scheduled change into the freeze is refused.
	in := start.Add(24 * time.Hour)
	inEnd := in.Add(time.Hour)
	if _, err := e.change.Update(admin, c.Number, UpdateInput{ScheduledStart: &in, ScheduledEnd: &inEnd}); !errors.Is(err, ErrGuard) {
		t.Fatalf("reschedule into freeze: %v, want ErrGuard", err)
	}
	// Moving it out of the freeze is fine; but the old window would fail implement.
	out := start.Add(72 * time.Hour)
	outEnd := out.Add(time.Hour)
	if _, err := e.change.Update(admin, c.Number, UpdateInput{ScheduledStart: &out, ScheduledEnd: &outEnd}); err != nil {
		t.Fatalf("reschedule out of freeze: %v", err)
	}
	if _, err := e.change.Update(admin, c.Number, UpdateInput{ScheduledStart: &start, ScheduledEnd: &end}); !errors.Is(err, ErrGuard) {
		t.Fatalf("reschedule back into freeze: %v, want ErrGuard", err)
	}
	e.mustExec(`UPDATE changes SET scheduled_start = $2, scheduled_end = $3 WHERE tenant_id = $1 AND id = $4`,
		e.tenantID, start, end, c.ID)
	if _, err := e.change.Submit(admin, c.Number); !errors.Is(err, ErrGuard) {
		t.Fatalf("resubmit inside freeze: %v, want ErrGuard", err)
	}
}

// Implement re-checks the freeze even after approval.
func TestFreezeBlocksImplement(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	start := time.Date(2027, 4, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	c, err := e.submit(admin, fullPlans(CreateInput{
		ShortDescription: "Rotate certs", Risk: "low", Impact: "low",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), c.Number, true, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := e.change.UpsertFreeze(e.as("manager"), FreezeInput{
		Name: "Late freeze", StartsAt: start.Add(-time.Hour), EndsAt: end.Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertFreeze: %v", err)
	}
	if _, err := e.change.Transition(admin, c.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("implement inside freeze: %v, want ErrGuard", err)
	}
}

// A standard change cannot have its risk raised past its model's cap.
func TestStandardRiskCapOnUpdate(t *testing.T) {
	e := newEnv(t)
	mgr := e.as("manager")
	if _, err := e.change.UpsertModel(mgr, "restart-svc", ModelInput{
		RiskCap: "low", ImplPlan: "restart", BackoutPlan: "start again",
	}); err != nil {
		t.Fatalf("UpsertModel: %v", err)
	}
	c, err := e.change.Create(e.as("agent"), CreateInput{
		ShortDescription: "Restart cache", Kind: "standard", Risk: "low", Model: "restart-svc",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := e.change.Update(e.as("agent"), c.Number, UpdateInput{Risk: sptr("high")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("raise risk past cap: %v, want ErrInvalid", err)
	}
	if _, err := e.change.Update(e.as("agent"), c.Number, UpdateInput{Risk: sptr("low")}); err != nil {
		t.Fatalf("risk within cap: %v", err)
	}
}

// Owners must be members of the caller's tenant.
func TestCreateOwnerMustBeTenantMember(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	var stranger string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'stranger', 'x')
		RETURNING id`, "stranger-"+e.tenantID+"@example.test").Scan(&stranger); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, stranger) })
	for _, owner := range []string{stranger, "not-a-uuid", "01a135ee-0000-7000-8000-000000000000"} {
		if _, err := e.change.Create(ctx, CreateInput{ShortDescription: "x", Owner: owner}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("owner %q: %v, want ErrInvalid", owner, err)
		}
	}
	c, err := e.change.Create(ctx, CreateInput{ShortDescription: "owned", Owner: e.users["manager"]})
	if err != nil {
		t.Fatalf("member owner: %v", err)
	}
	if c.OwnerID == nil || *c.OwnerID != e.users["manager"] {
		t.Fatalf("owner not set: %+v", c.OwnerID)
	}
}

// The requester cannot approve their own change while another candidate exists.
func TestRequesterCannotSelfApprove(t *testing.T) {
	e := newEnv(t)
	// a second agent makes the peer-review step multi-candidate
	var agent2 string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'agent two', 'x')
		RETURNING id`, "agent2-"+e.tenantID+"@example.test").Scan(&agent2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, agent2) })
	e.mustExec(`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'agent')`, e.tenantID, agent2)

	ctx := e.as("agent")
	c, err := e.submit(ctx, fullPlans(CreateInput{ShortDescription: "peer reviewed", Risk: "low", Impact: "low"}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, _, err := e.change.Decide(ctx, c.Number, true, "lgtm me"); !errors.Is(err, repo.ErrNotCandidate) {
		t.Fatalf("self-approve: %v, want ErrNotCandidate", err)
	}
	actor := tenant.Actor{UserID: agent2, TenantID: e.tenantID, Role: "agent", Email: "a2@example.test", Via: "test"}
	other := authz.WithGrant(tenant.WithActor(context.Background(), actor), authz.GrantFor(actor, nil))
	if _, outcome, err := e.change.Decide(other, c.Number, true, "ok"); err != nil || outcome != "approved" {
		t.Fatalf("peer approve: %v %s", err, outcome)
	}
}

func TestChangeGovernance(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")

	bare, err := e.submit(admin, fullPlans(CreateInput{
		ShortDescription: "No window", Risk: "low", Impact: "low",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), bare.Number, true, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change.Transition(admin, bare.Number, TransitionInput{To: "implement"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("implement without a schedule: %v", err)
	}

	start, end := openWindow()
	c, err := e.submit(admin, fullPlans(CreateInput{
		ShortDescription: "Windowed", Risk: "low", Impact: "low",
		ScheduledStart: &start, ScheduledEnd: &end,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.change.Decide(e.as("agent"), c.Number, true, "ok"); err != nil {
		t.Fatal(err)
	}
	later := time.Now().UTC().Add(2 * time.Hour)
	laterEnd := later.Add(30 * time.Minute)
	moved, err := e.change.Update(admin, c.Number, UpdateInput{ScheduledStart: &later, ScheduledEnd: &laterEnd})
	if err != nil {
		t.Fatalf("reschedule after approval: %v", err)
	}
	if moved.State != "schedule" {
		t.Fatalf("schedule edit must reopen approval, state %s", moved.State)
	}
	req, err := e.change.Approvals(admin, c.Number)
	if err != nil || req.State != "cancelled" {
		t.Fatalf("approval after schedule edit: %v %+v", err, req)
	}

	if _, err := e.change.UpsertModel(admin, "short", ModelInput{
		RiskCap: "low", MaxDurMins: 30, ImplPlan: "go", BackoutPlan: "back",
	}); err != nil {
		t.Fatal(err)
	}
	longEnd := start.Add(2 * time.Hour)
	if _, err := e.change.Create(admin, CreateInput{
		ShortDescription: "Too long", Kind: "standard", Model: "short", Risk: "low",
		ScheduledStart: &start, ScheduledEnd: &longEnd,
	}); !errors.Is(err, ErrGuard) {
		t.Fatalf("duration cap: %v", err)
	}

	owned, err := e.change.Create(e.as("agent"), CreateInput{ShortDescription: "Mine"})
	if err != nil {
		t.Fatal(err)
	}
	var otherID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'other agent', 'x')
		RETURNING id`, "other-"+e.tenantID+"@example.test").Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, otherID) })
	e.mustExec(`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'agent')`, e.tenantID, otherID)
	other := tenant.Actor{UserID: otherID, TenantID: e.tenantID, Role: "agent", Email: "o@example.test", Via: "test"}
	octx := authz.WithGrant(tenant.WithActor(context.Background(), other), authz.GrantFor(other, nil))
	if _, err := e.change.Update(octx, owned.Number, UpdateInput{Description: sptr("nope")}); !errors.Is(err, authz.ErrDenied{}) {
		t.Fatalf("stranger update: %v", err)
	}
	if err := e.change.Delete(octx, owned.Number); !errors.Is(err, authz.ErrDenied{}) {
		t.Fatalf("stranger delete: %v", err)
	}
	if _, err := e.change.Submit(octx, owned.Number); !errors.Is(err, authz.ErrDenied{}) {
		t.Fatalf("stranger submit: %v", err)
	}
}
