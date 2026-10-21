package seed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedProblems installs the Day-14 demo world: the recurring VPN roaming
// outages become a problem record walked to known_error with a full RCA
// trail, the MFA outage is a problem still under assessment, and the VPN
// incident is declared a major incident with one comms-log update and an
// open PIR. Idempotent: skips once any problem record exists.
func seedProblems(ctx context.Context, pool *pgxpool.Pool, prob *problem.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM problem_records WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed problems: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	roleID := func(role string) string {
		var id string
		err := pool.QueryRow(ctx, `
			SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
			WHERE m.tenant_id = $1 AND m.role = $2 ORDER BY u.created_at LIMIT 1`, tenantID, role).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ""
		}
		return id
	}
	adminID := roleID("admin")
	managerID := roleID("manager")
	if adminID == "" {
		return errors.New("seed problems: no admin user")
	}
	as := func(userID, role string) context.Context {
		actor := tenant.Actor{UserID: userID, TenantID: tenantID, Role: role,
			Email: role + "@demo.local", Name: "Seed " + role, Via: "seed"}
		c := tenant.WithActor(ctx, actor)
		c = authz.WithGrant(c, authz.GrantFor(actor, nil))
		return db.WithTenant(c, tenantID)
	}
	admin := as(adminID, "admin")
	agent := as(roleID("agent"), "agent")

	// Demo ticket numbers the scenario hangs off (seeded by seedDemoTickets).
	var vpnInc, mfaInc string
	if err := pool.QueryRow(ctx, `
		SELECT number FROM tickets WHERE tenant_id = $1
		  AND title = 'VPN drops when roaming between office floors' LIMIT 1`, tenantID).Scan(&vpnInc); err != nil {
		return fmt.Errorf("seed problems: vpn incident: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT number FROM tickets WHERE tenant_id = $1
		  AND title = 'MFA enrolment code never arrives' LIMIT 1`, tenantID).Scan(&mfaInc); err != nil {
		return fmt.Errorf("seed problems: mfa incident: %w", err)
	}
	var vpnArticle string
	if err := pool.QueryRow(ctx, `
		SELECT number FROM kb_articles WHERE tenant_id = $1
		  AND title = 'VPN troubleshooting for remote workers' LIMIT 1`, tenantID).Scan(&vpnArticle); err != nil {
		return fmt.Errorf("seed problems: vpn article: %w", err)
	}

	// --- the known error ---------------------------------------------------------

	p, err := prob.Create(admin, problem.CreateInput{
		Title:     "VPN sessions drop when roaming between office floors",
		Severity:  "high",
		Detection: "service desk pattern: same report once a week for two months",
		Cause: "Controller image 9.1.x pins roaming clients to the old controller via stale ARP entries; " +
			"fixed upstream in 9.2.1. Track: the field upgrade runs as a standard change.",
		Tickets: []string{vpnInc},
		Owner:   managerID,
		FiveWhys: []repo.Why{
			{Question: "Why do sessions drop when roaming?", Answer: "The client re-associates but traffic still routes to the old controller."},
			{Question: "Why does traffic follow the old controller?", Answer: "Stale ARP entries are never flushed on roam."},
			{Question: "Why were stale entries tolerated?", Answer: "Image 9.1.x shipped with the roaming fix disabled by default."},
			{Question: "Why was nobody notified?", Answer: "Individual tickets were closed as one-off flaky Wi-Fi; nobody counted them."},
			{Question: "Why was nobody counting?", Answer: "The service desk had no problem-management process before quikticket."},
		},
		Fishbone: map[string][]string{
			"technology":  {"stale ARP on 9.1.x controllers", "roaming fix disabled in image default"},
			"process":     {"no cross-ticket pattern review"},
			"people":      {"users learned to reconnect, masking severity"},
			"environment": {"floor-to-floor AP overlap is dense"},
		},
	})
	if err != nil {
		return fmt.Errorf("seed problems: create vpn problem: %w", err)
	}
	for _, to := range []string{"assess", "investigate", "fix"} {
		if _, err := prob.Transition(admin, p.Number, problem.TransitionInput{To: to}); err != nil {
			return fmt.Errorf("seed problems: %s → %s: %w", p.Number, to, err)
		}
	}
	if _, err := prob.AttachKnownError(agent, p.Number, vpnArticle); err != nil {
		return fmt.Errorf("seed problems: known error: %w", err)
	}
	if _, err := prob.Transition(admin, p.Number, problem.TransitionInput{To: "known_error"}); err != nil {
		return fmt.Errorf("seed problems: to known_error: %w", err)
	}

	// --- the one still being assessed -----------------------------------------------

	mfa, err := prob.Create(admin, problem.CreateInput{
		Title:     "MFA enrolment codes intermittently undelivered",
		Severity:  "medium",
		Detection: "escalation from the service desk queue",
		Tickets:   []string{mfaInc},
	})
	if err != nil {
		return fmt.Errorf("seed problems: create mfa problem: %w", err)
	}
	if _, err := prob.Transition(agent, mfa.Number, problem.TransitionInput{To: "assess"}); err != nil {
		return fmt.Errorf("seed problems: mfa assess: %w", err)
	}
	if _, err := prob.AddWhy(agent, mfa.Number, repo.Why{
		Question: "Why are codes undelivered?",
		Answer:   "Unknown yet — SMS gateway logs show accepted-but-unrouted for some carriers.",
	}); err != nil {
		return fmt.Errorf("seed problems: mfa why: %w", err)
	}

	// --- the major declaration ---------------------------------------------------------

	if _, err := prob.Declare(admin, problem.DeclareInput{
		Ticket:   vpnInc,
		Severity: "critical",
		Impact: "Roughly 200 remote and roaming staff lose connectivity mid-session; " +
			"video calls drop for the whole sales org.",
		Commander: managerID,
	}); err != nil {
		return fmt.Errorf("seed problems: declare: %w", err)
	}
	if _, err := prob.PostComm(admin, vpnInc, problem.CommInput{
		Kind: "stakeholder",
		Body: "Confirmed controller firmware as the cause; controller upgrade scheduled as a standard change. " +
			"Workaround: reconnect after roaming.",
	}); err != nil {
		return fmt.Errorf("seed problems: comms: %w", err)
	}

	logger.Info("seed problems complete", "problem", p.Number, "incident", vpnInc)
	return nil
}
