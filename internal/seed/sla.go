package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedSLA installs the demo SLA world: one 8x5 calendar and three policies so
// the demo tickets land with live timers — 24x7 for criticals, business hours
// for highs and service requests. Idempotent, like the routing seed: if any
// policy exists the SLA admin has opinions of their own and we stay out.
func seedSLA(ctx context.Context, pool *pgxpool.Pool, svc *sla.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sla_policies WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed sla: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	var adminID, adminEmail string
	if err := pool.QueryRow(ctx, `
		SELECT u.id, u.email FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&adminID, &adminEmail); err != nil {
		return fmt.Errorf("seed sla: no admin user: %w", err)
	}
	admin := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: tenant.RoleAdmin,
		Email: adminEmail, Name: "Seed Admin", Via: "seed"}
	ctx = tenant.WithActor(ctx, admin)
	ctx = authz.WithGrant(ctx, authz.GrantFor(admin, nil))
	ctx = db.WithTenant(ctx, tenantID)

	hours := json.RawMessage(`{"mon":[{"start":"08:00","end":"17:00"}],
		"tue":[{"start":"08:00","end":"17:00"}],"wed":[{"start":"08:00","end":"17:00"}],
		"thu":[{"start":"08:00","end":"17:00"}],"fri":[{"start":"08:00","end":"17:00"}]}`)
	if _, err := svc.UpsertCalendar(ctx, "Business Hours", sla.CalendarInput{
		Description: "Monday to Friday, 08:00–17:00 UTC",
		Timezone:    "UTC",
		Hours:       hours,
	}); err != nil {
		return fmt.Errorf("seed sla: calendar: %w", err)
	}

	policies := []struct {
		name string
		in   sla.PolicyInput
	}{
		{"critical-24x7", sla.PolicyInput{
			Description:       "Critical incidents are worked around the clock",
			Sort:              10,
			Conditions:        json.RawMessage(`[{"field":"type","op":"eq","value":"incident"},{"field":"priority","op":"eq","value":"critical"}]`),
			FirstResponseMins: ptr(30),
			ResolutionMins:    ptr(240),
			WarnPercent:       ptr(50),
			EscalateGroup:     "Service Desk",
		}},
		{"high-business", sla.PolicyInput{
			Description:       "High priority during business hours",
			Sort:              20,
			Conditions:        json.RawMessage(`[{"field":"priority","op":"eq","value":"high"}]`),
			Calendar:          "Business Hours",
			FirstResponseMins: ptr(120),
			ResolutionMins:    ptr(480),
		}},
		{"request-business", sla.PolicyInput{
			Description:       "Service requests within two business days",
			Sort:              30,
			Conditions:        json.RawMessage(`[{"field":"type","op":"eq","value":"service_request"}]`),
			Calendar:          "Business Hours",
			FirstResponseMins: ptr(240),
			ResolutionMins:    ptr(960),
		}},
	}
	for _, p := range policies {
		if _, err := svc.UpsertPolicy(ctx, p.name, p.in); err != nil {
			return fmt.Errorf("seed sla: policy %s: %w", p.name, err)
		}
	}
	logger.Info("seeded sla", "tenant", tenantID, "policies", len(policies))
	return nil
}

func ptr(v int) *int { return &v }
