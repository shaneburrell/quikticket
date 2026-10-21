package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedRouting installs a starter routing setup: two teams, two queues, and two
// rules that show the shape of the rulebook without pretending to know the
// tenant's real org chart. Everything is editable through the admin API.
func seedRouting(ctx context.Context, pool *pgxpool.Pool, svc *routing.Service, tenantID string, logger *slog.Logger) error {
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM routing_rules WHERE tenant_id = $1`, tenantID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil // tenant already configured; never trample real settings
	}

	// Act as the bootstrap admin: the seed proves the same permission path clients use.
	var adminID, adminEmail string
	if err := pool.QueryRow(ctx, `
		SELECT u.id, u.email FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&adminID, &adminEmail); err != nil {
		return fmt.Errorf("seed routing: no admin user: %w", err)
	}
	var agentID, requesterID string
	if err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'agent' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&agentID); err != nil {
		return fmt.Errorf("seed routing: no agent user: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'requester' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&requesterID); err != nil {
		return fmt.Errorf("seed routing: no requester user: %w", err)
	}

	admin := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: tenant.RoleAdmin,
		Email: adminEmail, Name: "Seed Admin", Via: "seed"}
	ctx = tenant.WithActor(ctx, admin)
	ctx = authz.WithGrant(ctx, authz.GrantFor(admin, nil))
	ctx = db.WithTenant(ctx, tenantID)

	desk, err := svc.UpsertGroup(ctx, "Service Desk", routing.GroupInput{
		Description: "Front line: incidents and requests land here by default.",
		Strategy:    "round_robin",
		Members: []routing.MemberSpec{
			{UserID: adminID, Role: "lead"},
			{UserID: agentID},
		},
	})
	if err != nil {
		return fmt.Errorf("seed routing: group Service Desk: %w", err)
	}
	if _, err := svc.UpsertGroup(ctx, "Network Team", routing.GroupInput{
		Description: "Network and VPN specialists.",
		Strategy:    "round_robin",
		Members: []routing.MemberSpec{
			{UserID: agentID, Role: "lead"},
		},
	}); err != nil {
		return fmt.Errorf("seed routing: group Network Team: %w", err)
	}

	if _, err := svc.UpsertQueue(ctx, "service-desk", routing.QueueInput{
		Description: "Default open work for the front line.", Group: desk.Group.Name, Sort: 10,
	}); err != nil {
		return fmt.Errorf("seed routing: queue service-desk: %w", err)
	}
	if _, err := svc.UpsertQueue(ctx, "network-team", routing.QueueInput{
		Description: "Networking specialists' inbox.", Group: "Network Team", Sort: 20,
	}); err != nil {
		return fmt.Errorf("seed routing: queue network-team: %w", err)
	}

	rules := []struct {
		name string
		in   routing.RuleInput
	}{
		{"critical-incidents", routing.RuleInput{
			Description: "Critical incidents jump straight to the service desk lead.",
			Sort:        10,
			Conditions:  json.RawMessage(`[{"field":"type","op":"eq","value":"incident"},{"field":"priority","op":"in","value":["critical"]}]`),
			Actions:     routing.Actions{Queue: "service-desk", Group: "Service Desk", Assign: "lead"},
		}},
		{"network-to-specialists", routing.RuleInput{
			Description: "Anything categorised as network goes to the network team, round-robin.",
			Sort:        20,
			Conditions:  json.RawMessage(`[{"field":"category","op":"eq","value":"network"}]`),
			Actions:     routing.Actions{Queue: "network-team", Group: "Network Team", Assign: "round_robin"},
		}},
	}
	for _, r := range rules {
		if _, err := svc.UpsertRule(ctx, r.name, r.in); err != nil {
			return fmt.Errorf("seed routing: rule %s: %w", r.name, err)
		}
	}
	logger.Info("seeded routing defaults", "tenant_id", tenantID, "rules", len(rules))
	return nil
}
