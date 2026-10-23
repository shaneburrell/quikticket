// Package seed creates demo data so a fresh database is immediately usable.
package seed

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Run is idempotent: existing rows are left alone, missing rows are created.
// Production and staging refuse unless break-glass is set and the bootstrap
// passwords are not the defaults. Both `quikticket seed` and `quikticket serve --seed`
// call this function, so the refusal applies without a cli change.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) error {
	if err := guard(cfg); err != nil {
		return err
	}
	b := cfg.Bootstrap

	var tenantID string
	err := pool.QueryRow(ctx, `
		INSERT INTO tenants (slug, name, ticket_prefix)
		VALUES ($1, $2, 'TKT')
		ON CONFLICT (slug) DO UPDATE SET name = EXCLUDED.name
		RETURNING id`, b.TenantSlug, b.TenantName).Scan(&tenantID)
	if err != nil {
		return fmt.Errorf("seed tenant: %w", err)
	}

	users := []struct {
		email, name, role, password string
	}{
		{b.AdminEmail, "Demo Admin", "admin", b.AdminPassword},
		{"manager@demo.local", "Demo Manager", "manager", b.AdminPassword},
		{b.AgentEmail, "Demo Agent", "agent", b.AgentPassword},
		{b.RequesterEmail, "Demo Requester", "requester", b.RequesterPassword},
	}

	for _, u := range users {
		hash, err := authn.HashPassword(u.password)
		if err != nil {
			return fmt.Errorf("hash password: %w", err)
		}
		var userID string
		err = pool.QueryRow(ctx, `
			INSERT INTO users (email, password_hash, display_name, title)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (email) DO UPDATE SET display_name = EXCLUDED.display_name
			RETURNING id`, u.email, hash, u.name, titleFor(u.role)).Scan(&userID)
		if err != nil {
			return fmt.Errorf("seed user %s: %w", u.email, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO memberships (tenant_id, user_id, role)
			VALUES ($1, $2, $3)
			ON CONFLICT (tenant_id, user_id) DO UPDATE SET role = EXCLUDED.role`,
			tenantID, userID, u.role); err != nil {
			return fmt.Errorf("seed membership: %w", err)
		}
		logger.Info("seeded user", "email", u.email, "role", u.role)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO app_meta (key, value) VALUES ('seeded', 'true'::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = 'true'::jsonb, updated_at = clock_timestamp()`,
	); err != nil {
		return fmt.Errorf("seed marker: %w", err)
	}

	// Built-in roles are inserted by the migration for tenants that already exist; a
	// tenant created after that needs its own copy.
	if _, err := pool.Exec(ctx, `
		INSERT INTO roles (tenant_id, name, description, is_builtin)
		SELECT $1, r.name, r.description, true
		FROM (VALUES
			('admin',     'Full control of the tenant'),
			('manager',   'Agents plus reporting, SLA and workflow configuration'),
			('agent',     'Work queues, tickets, CI and knowledge'),
			('requester', 'Raise and follow up on their own requests'),
			('readonly',  'Read everything, change nothing')
		) AS r(name, description)
		ON CONFLICT (tenant_id, name) DO NOTHING`, tenantID); err != nil {
		return fmt.Errorf("seed roles: %w", err)
	}

	if err := seedTickets(ctx, pool, tenantID, logger); err != nil {
		return err
	}
	// Routing is installed before demo tickets so they land in queues exactly as a
	// live create would, proving the rulebook on every fresh boot.
	routingSvc := routing.New(cfg, pool, logger)
	if err := seedRouting(ctx, pool, routingSvc, tenantID, logger); err != nil {
		return err
	}
	slaSvc := sla.New(cfg, pool, logger, nil)
	if err := seedSLA(ctx, pool, slaSvc, tenantID, logger); err != nil {
		return err
	}
	ticketSvc := tickets.New(cfg, pool, logger)
	ticketSvc.SetRouter(routingSvc)
	ticketSvc.SetSLA(slaSvc)
	if err := seedDemoTickets(ctx, pool, ticketSvc, tenantID, logger); err != nil {
		return err
	}
	cmdbSvc := cmdb.New(cfg, pool, logger)
	if err := seedCMDB(ctx, pool, cmdbSvc, tenantID, logger); err != nil {
		return err
	}
	changeSvc := change.New(cfg, pool, logger)
	if err := seedChange(ctx, pool, changeSvc, tenantID, logger); err != nil {
		return err
	}
	kbSvc := kb.New(cfg, pool, logger)
	catSvc := catalog.New(cfg, pool, logger, ticketSvc, changeSvc)
	if err := seedCatalogKB(ctx, pool, catSvc, kbSvc, tenantID, logger); err != nil {
		return err
	}
	probSvc := problem.New(cfg, pool, logger)
	if err := seedProblems(ctx, pool, probSvc, tenantID, logger); err != nil {
		return err
	}
	oncallSvc := oncall.New(cfg, pool, logger, routingSvc)
	if err := seedOncall(ctx, pool, oncallSvc, tenantID, logger); err != nil {
		return err
	}

	logger.Info("seed complete", "tenant", b.TenantSlug, "admin", b.AdminEmail)
	return nil
}

func titleFor(role string) string {
	switch role {
	case "admin":
		return "IT Administrator"
	case "agent":
		return "Service Desk Agent"
	default:
		return "End User"
	}
}
