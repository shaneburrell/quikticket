package seed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedOncall puts the Day-14 on-call demo on the map: an agent is on for the
// network team right now, and a manager override covers the weekend. Skips
// itself once any shift exists.
func seedOncall(ctx context.Context, pool *pgxpool.Pool, svc *oncall.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM on_call_shifts WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed oncall: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	var groupID, agentID, managerID string
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE tenant_id = $1 AND name = 'Network Team' LIMIT 1`, tenantID).Scan(&groupID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			logger.Warn("seed oncall: no network-team group; skipping")
			return nil
		}
		return fmt.Errorf("seed oncall: group: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT u.id::text FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'agent' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&agentID); err != nil {
		return fmt.Errorf("seed oncall: agent: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT u.id::text FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'manager' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&managerID); err != nil {
		return fmt.Errorf("seed oncall: manager: %w", err)
	}

	var adminID string
	if err := pool.QueryRow(ctx, `
		SELECT u.id::text FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&adminID); err != nil {
		return fmt.Errorf("seed oncall: admin: %w", err)
	}
	admin := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: "admin",
		Email: "admin@demo.local", Name: "Seed admin", Via: "seed"}
	as := tenant.WithActor(ctx, admin)
	as = authz.WithGrant(as, authz.GrantFor(admin, nil))
	as = db.WithTenant(as, tenantID)

	now := time.Now().UTC().Truncate(time.Minute)
	if _, err := svc.Create(as, oncall.ShiftInput{
		Group: groupID, User: agentID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(3 * 24 * time.Hour),
		Kind: "schedule", Note: "demo rota — VPN and network incidents",
	}); err != nil {
		return fmt.Errorf("seed oncall: agent shift: %w", err)
	}
	if _, err := svc.Create(as, oncall.ShiftInput{
		Group: groupID, User: managerID, StartsAt: now.Add(3 * 24 * time.Hour), EndsAt: now.Add(5 * 24 * time.Hour),
		Kind: "override", Note: "weekend override while the agent is on leave",
	}); err != nil {
		return fmt.Errorf("seed oncall: manager override: %w", err)
	}
	logger.Info("seed oncall complete", "group", groupID)
	return nil
}
