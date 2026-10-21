package seed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedChange installs the demo change-management world on top of the CMDB one:
// two standard models, a release, and three live changes covering the
// acceptance lines — a normal change on the critical Customer Portal sitting
// in the CAB with two pending approvals (service owner first), a high-risk DB
// change that deliberately collides with the seeded maintenance window, and an
// emergency change on the fast path. The changes are created and submitted by
// the demo *agent*, so no step auto-skips as self-approval. Idempotent like
// every other seed: if any change exists we stay out.
func seedChange(ctx context.Context, pool *pgxpool.Pool, svc *change.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM changes WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed change: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	var adminID string
	var agentID string
	if err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&adminID); err != nil {
		return fmt.Errorf("seed change: no admin user: %w", err)
	}
	err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'agent' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&agentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("seed change: find agent: %w", err)
	}
	if agentID == "" {
		agentID = adminID // single-human demo tenant
	}

	as := func(userID, role string) context.Context {
		actor := tenant.Actor{UserID: userID, TenantID: tenantID, Role: role,
			Email: role + "@demo.local", Name: "Seed " + role, Via: "seed"}
		c := tenant.WithActor(ctx, actor)
		c = authz.WithGrant(c, authz.GrantFor(actor, nil))
		return db.WithTenant(c, tenantID)
	}
	admin := as(adminID, "admin")
	agent := as(agentID, "agent")

	tasks, _ := json.Marshal([]map[string]any{
		{"desc": "Announce window", "done": false},
		{"desc": "Run procedure", "done": false},
		{"desc": "Verify service health", "done": false},
	})

	if _, err := svc.UpsertModel(admin, "Restart Application Service", change.ModelInput{
		Description: "Rolling restart of a stateless app service",
		RiskCap:     "low", MaxDurMins: 30,
		ImplPlan:    "Drain node → restart service → restore node, one node at a time.",
		BackoutPlan: "Service is stateless; a failed restart is backed out by the next restart.",
		Tasks:       tasks,
	}); err != nil {
		return fmt.Errorf("seed change: model: %w", err)
	}
	if _, err := svc.UpsertModel(admin, "Firewall Rule Update", change.ModelInput{
		Description: "Pre-approved firewall rule change on the edge tier",
		RiskCap:     "moderate", MaxDurMins: 60,
		ImplPlan:    "Apply rule via IaC PR with plan output attached.",
		BackoutPlan: "Revert the PR and re-apply the previous ruleset.",
	}); err != nil {
		return fmt.Errorf("seed change: model 2: %w", err)
	}

	inTwoWeeks := time.Now().UTC().Add(14 * 24 * time.Hour).Truncate(time.Hour)
	if _, err := svc.UpsertRelease(admin, "Q4 Platform Release", change.ReleaseInput{
		Description: "Quarterly platform + portal release train",
		PlannedOn:   inTwoWeeks.Add(3 * 24 * time.Hour).Format("2006-01-02"),
		State:       "planned",
	}); err != nil {
		return fmt.Errorf("seed change: release: %w", err)
	}

	// 1. Normal change on the critical service: two approvals (service owner,
	//    then change manager), both still waiting — the CAB queue has work.
	portal, err := svc.Create(agent, change.CreateInput{
		ShortDescription: "Ship portal checkout flow v4.3",
		Description:      "Adds guest checkout behind a flag; feature-flagged rollback.",
		CI:               "Customer Portal",
		Release:          "Q4 Platform Release",
		ImplPlan:         "Deploy canary on web-02 → smoke → roll web-01.",
		BackoutPlan:      "Flip checkout_v43 flag off; redeploy previous build if the flag is not enough.",
		Impact:           "critical", Risk: "moderate",
	})
	if err != nil {
		return fmt.Errorf("seed change: portal change: %w", err)
	}
	if _, err := svc.Submit(agent, portal.Number); err != nil {
		return fmt.Errorf("seed change: submit portal change: %w", err)
	}

	// 2. High-risk DB change scheduled straight through the seeded maintenance
	//    window — the conflict scan must flag it on the schedule transition.
	winStart := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Hour)
	dbChg, err := svc.Create(agent, change.CreateInput{
		ShortDescription: "Enable logical replication on postgres-primary",
		Description:      "Prep for the analytics warehouse feed.",
		CI:               "postgres-primary",
		ImplPlan:         "Set wal_level=logical in postgresql.conf, rolling restart of the cluster.",
		BackoutPlan:      "Restore previous postgresql.conf, restart, drop publication.",
		Impact:           "high", Risk: "high",
	})
	if err != nil {
		return fmt.Errorf("seed change: db change: %w", err)
	}
	if _, err := svc.Transition(agent, dbChg.Number, change.TransitionInput{To: "assess"}); err != nil {
		return fmt.Errorf("seed change: db assess: %w", err)
	}
	winEnd := winStart.Add(time.Hour)
	if _, err := svc.Transition(agent, dbChg.Number, change.TransitionInput{
		To: "schedule", ScheduledStart: &winStart, ScheduledEnd: &winEnd,
	}); err != nil {
		return fmt.Errorf("seed change: db schedule: %w", err)
	}
	if _, err := svc.Submit(agent, dbChg.Number); err != nil {
		return fmt.Errorf("seed change: submit db change: %w", err)
	}

	// 3. Emergency change on the WAN router: one manager step, 2h clock.
	emu, err := svc.Create(agent, change.CreateInput{
		ShortDescription: "Replace failing edge-router power supply",
		CI:               "edge-router",
		Kind:             "emergency",
		Impact:           "high", Risk: "moderate",
		ImplPlan:    "Fail over to redundant router, swap PSU in the field.",
		BackoutPlan: "Re-seat old PSU; fail back over if the swap regresses.",
	})
	if err != nil {
		return fmt.Errorf("seed change: emergency change: %w", err)
	}
	if _, err := svc.Submit(agent, emu.Number); err != nil {
		return fmt.Errorf("seed change: submit emergency: %w", err)
	}

	// 4. Standard change through a pre-approved model: no approval needed.
	std, err := svc.Create(agent, change.CreateInput{
		ShortDescription: "Weekly restart of portal-app (standard)",
		CI:               "portal-app",
		Kind:             "standard", Model: "Restart Application Service",
		Impact: "low", Risk: "low",
	})
	if err != nil {
		return fmt.Errorf("seed change: standard change: %w", err)
	}
	if _, err := svc.Submit(agent, std.Number); err != nil {
		return fmt.Errorf("seed change: submit standard: %w", err)
	}

	logger.Info("seeded change management", "tenant", tenantID, "changes", 4, "models", 2)
	return nil
}
