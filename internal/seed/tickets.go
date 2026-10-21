package seed

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// seedTickets installs the shipped ticket workflow (types, states, transitions, custom
// fields). The definitions live with the repository layer so tests and production install
// precisely the same thing.
func seedTickets(ctx context.Context, pool *pgxpool.Pool, tenantID string, logger *slog.Logger) error {
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		return err
	}
	logger.Info("seeded ticket workflow", "tenant_id", tenantID)
	return nil
}

// seedDemoTickets creates a handful of tickets through the real service so the demo
// database exercises the same path as any client, and so the workflow guards are proven
// on every boot of an empty stack.
func seedDemoTickets(ctx context.Context, pool *pgxpool.Pool, svc *tickets.Service, tenantID string, logger *slog.Logger) error {
	var existing int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tickets`).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return nil // never duplicate demo data
	}

	var agentID, requesterID string
	if err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'agent' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&agentID); err != nil {
		return fmt.Errorf("seed tickets: no agent user: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'requester' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&requesterID); err != nil {
		return fmt.Errorf("seed tickets: no requester user: %w", err)
	}

	// Act as the bootstrap admin: the demo data must pass the same rules as any client.
	admin := tenant.Actor{
		UserID: agentID, TenantID: tenantID, Role: tenant.RoleAgent,
		Email: "seed@quikticket.local", Name: "Demo Agent", Via: "seed",
	}
	ctx = tenant.WithActor(ctx, admin)
	ctx = authz.WithGrant(ctx, authz.GrantFor(admin, nil))
	ctx = db.WithTenant(ctx, tenantID)

	tix := []tickets.CreateInput{
		{
			Type: "incident", Title: "VPN drops when roaming between office floors",
			Description: "Since the wireless controller firmware update the AnyConnect client drops " +
				"every time a laptop moves between the first and second floor APs. Affects about 40 users.",
			Impact: "high", Urgency: "high", Category: "network", Subcategory: "vpn",
			Tags:       []string{"vpn", "wifi", "field"},
			Custom:     map[string]any{"site": "emea", "affected_service": "Remote access"},
			AssigneeID: agentID,
			Comment:    "Escalated from the service desk; two more reports in the last hour.",
		},
		{
			Type: "incident", Title: "MFA enrolment code never arrives",
			Description: "New joiner cannot finish MFA enrolment: the SMS code is never received.",
			Impact:      "medium", Urgency: "high", Category: "identity", Tags: []string{"mfa", "onboarding"},
			Custom: map[string]any{"site": "apac"},
		},
		{
			Type: "incident", Title: "Laptop will not boot after Tuesday's patch",
			Description: "Blue screen loop after the cumulative update; safe mode works.",
			Impact:      "medium", Urgency: "medium", Category: "endpoint", Tags: []string{"windows", "patching"},
			Comment: "Pulled the machine from the fleet and started a restore.",
		},
		{
			Type: "service_request", Title: "Second monitor for finance close",
			Description: "Finance needs a second monitor at desk 4E before month-end close.",
			Impact:      "low", Urgency: "medium", Status: "awaiting_approval",
			Custom: map[string]any{"justification": "Month-end close cannot be done on one screen."},
		},
		{
			Type: "service_request", Title: "Onboard summer interns (6 seats)",
			Description: "Six accounts, laptops and building badges needed for the intern cohort.",
			Impact:      "medium", Urgency: "low", Tags: []string{"onboarding"},
			AssigneeID: agentID,
		},
		{
			Type: "problem", Title: "Repeated failovers in the reporting database",
			Description: "Three unplanned failovers in two weeks; incidents keep being closed as no-fault-found.",
			Impact:      "critical", Urgency: "high", Status: "analyze",
			Tags: []string{"database", "reliability"},
		},
	}

	var first, second string
	for i, in := range tix {
		if in.RequesterID == "" {
			in.RequesterID = requesterID
		}
		if in.Source == "" {
			in.Source = "import"
		}
		t, err := svc.Create(ctx, in)
		if err != nil {
			return fmt.Errorf("seed ticket %d: %w", i+1, err)
		}
		if i == 0 {
			first = t.ID
		}
		if i == 2 {
			second = t.ID
		}
	}
	if first != "" && second != "" {
		if err := svc.AddLink(ctx, second, first, "related_to"); err != nil {
			return fmt.Errorf("seed link: %w", err)
		}
	}
	logger.Info("seeded demo tickets", "count", len(tix))
	return nil
}
