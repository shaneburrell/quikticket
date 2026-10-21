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
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedCMDB installs the demo service registry. The shape is deliberate:
// "Customer Portal (service) → portal-app on web-01 → postgres-primary" so
// asking "what breaks if postgres-primary dies?" over MCP must answer
// portal-app, auth-svc, postgres-replica (depth 1) and Customer Portal
// (depth 2). Like the routing and SLA seeds it is idempotent: if any CI type
// exists the CMDB admin has their own taxonomy and we stay out.
func seedCMDB(ctx context.Context, pool *pgxpool.Pool, svc *cmdb.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ci_types WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed cmdb: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	var adminID, adminEmail string
	if err := pool.QueryRow(ctx, `
		SELECT u.id, u.email FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&adminID, &adminEmail); err != nil {
		return fmt.Errorf("seed cmdb: no admin user: %w", err)
	}
	admin := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: tenant.RoleAdmin,
		Email: adminEmail, Name: "Seed Admin", Via: "seed"}
	ctx = tenant.WithActor(ctx, admin)
	ctx = authz.WithGrant(ctx, authz.GrantFor(admin, nil))
	ctx = db.WithTenant(ctx, tenantID)

	types := []struct{ name, class, desc string }{
		{"Service", "service", "Business-facing service node"},
		{"Application", "application", "Deployed application"},
		{"Database", "database", "Stateful data service"},
		{"Server", "hardware", "Physical or virtual server"},
		{"Network Device", "network", "Switches, balancers, routers"},
		{"SaaS App", "cloud", "Third-party cloud service"},
	}
	for _, t := range types {
		if _, err := svc.UpsertType(ctx, t.name, cmdb.TypeInput{
			Class: t.class, Description: t.desc,
		}); err != nil {
			return fmt.Errorf("seed cmdb: type %s: %w", t.name, err)
		}
	}

	str := func(s string) *string { return &s }
	cis := []struct {
		name, ctype, crit, desc string
		attrs                   string
	}{
		{"Customer Portal", "Service", "critical", "Self-service customer front door", `{}`},
		{"portal-app", "Application", "critical", "Portal web application, two instances", `{"app_version": "4.2.1", "repo": "git.internal/portal"}`},
		{"auth-svc", "Application", "high", "SSO / authentication service", `{"app_version": "2.9.0"}`},
		{"postgres-primary", "Database", "critical", "Primary Postgres cluster member", `{"engine": "PostgreSQL", "engine_version": "18.6", "port": 5432}`},
		{"postgres-replica", "Database", "high", "Hot standby replica", `{"engine": "PostgreSQL", "engine_version": "18.6", "port": 5433}`},
		{"redis-cache", "Database", "medium", "Session cache", `{"engine": "Redis", "engine_version": "7.4"}`},
		{"web-01", "Server", "high", "Frontend VM, hyperv-01", `{"role": "web", "ip": "10.0.4.11", "vcpu": 4}`},
		{"web-02", "Server", "high", "Frontend VM, hyperv-01", `{"role": "web", "ip": "10.0.4.12", "vcpu": 4}`},
		{"db-host01", "Server", "critical", "Database host, rack A2", `{"role": "db", "ip": "10.0.4.20"}`},
		{"db-host02", "Server", "medium", "Standby database host, rack B1", `{"role": "db", "ip": "10.0.4.21"}`},
		{"hyperv-01", "Server", "high", "Virtualization host", `{"role": "hypervisor", "ip": "10.0.4.5"}`},
		{"lb-01", "Network Device", "high", "Load balancer VIP for the portal tier", `{"model": "HAProxy 3.0", "vip": "10.0.4.2"}`},
		{"edge-router", "Network Device", "medium", "WAN edge router", `{"model": "Juniper MX204"}`},
	}
	for _, c := range cis {
		if _, err := svc.Create(ctx, c.name, cmdb.CIInput{
			Type: c.ctype, Criticality: str(c.crit), Description: str(c.desc),
			Attributes: json.RawMessage(c.attrs), Location: str("HQ"),
			SupportGroup: str("Infrastructure"),
		}); err != nil {
			return fmt.Errorf("seed cmdb: ci %s: %w", c.name, err)
		}
	}

	rel := func(source, relation, target string) error {
		_, err := svc.AddRelationship(ctx, cmdb.RelationshipInput{Source: source, Target: target, Relation: relation})
		if err != nil {
			return fmt.Errorf("seed cmdb: %s %s %s: %w", source, relation, target, err)
		}
		return nil
	}
	// Reads forward: "portal-app depends_on postgres-primary". Blast radius
	// walks these backwards, so postgres-primary dying must list depth-1
	// portal-app, auth-svc, postgres-replica and depth-2 Customer Portal.
	for _, r := range [][3]string{
		{"postgres-primary", "runs_on", "db-host01"},
		{"postgres-replica", "runs_on", "db-host02"},
		{"postgres-replica", "depends_on", "postgres-primary"},
		{"portal-app", "runs_on", "web-01"},
		{"portal-app", "depends_on", "postgres-primary"},
		{"portal-app", "depends_on", "redis-cache"},
		{"Customer Portal", "depends_on", "portal-app"},
		{"Customer Portal", "depends_on", "auth-svc"},
		{"auth-svc", "depends_on", "postgres-primary"},
		{"auth-svc", "runs_on", "web-02"},
		{"web-01", "runs_on", "hyperv-01"},
		{"web-02", "runs_on", "hyperv-01"},
		{"web-01", "load_balanced_by", "lb-01"},
		{"web-02", "load_balanced_by", "lb-01"},
	} {
		if err := rel(r[0], r[1], r[2]); err != nil {
			return err
		}
	}
	// Soft edge: a cut WAN still lets the LAN talk, everything is just degraded.
	if err := rel("db-host01", "connects_to", "edge-router"); err != nil {
		return err
	}

	if _, err := svc.UpsertService(ctx, "Customer Portal", cmdb.ServiceInput{
		Description: "Revenue-bearing self-service portal",
		CI:          "Customer Portal",
		Criticality: "critical",
		OwnerID:     &adminID,
		SLAPolicy:   "high-business",
	}); err != nil {
		return fmt.Errorf("seed cmdb: business service: %w", err)
	}

	patchStart := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Hour)
	if _, err := svc.UpsertWindow(ctx, "Database host patching", cmdb.WindowInput{
		Description: "Quarterly kernel + Postgres minor patch",
		Kind:        "planned",
		StartAt:     patchStart,
		EndAt:       patchStart.Add(2 * time.Hour),
		CIs:         []string{"db-host01", "db-host02"},
	}); err != nil {
		return fmt.Errorf("seed cmdb: window: %w", err)
	}

	if _, err := svc.UpsertContract(ctx, "CT-1001", cmdb.ContractInput{
		Title: "Dell ProSupport Plus", Vendor: "Dell", Kind: "support",
		StartDate: time.Now().UTC().AddDate(-1, 0, 0).Format("2006-01-02"),
		EndDate:   time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02"),
		Value:     1200, AutoRenew: true, OwnerID: adminID,
	}); err != nil {
		return fmt.Errorf("seed cmdb: contract: %w", err)
	}

	assets := []struct {
		tag, name, class, serial, model, vendor, status, ci, costCenter string
		cost                                                            float64
		assignAdmin                                                     bool
	}{
		{"AST-0001", "Dell PowerEdge R760 (db-host01)", "hardware", "SNR760X1", "PowerEdge R760", "Dell", "deployed", "db-host01", "CC-INFRA", 8200, false},
		{"AST-0002", "Dell PowerEdge R760 (db-host02)", "hardware", "SNR760X2", "PowerEdge R760", "Dell", "deployed", "db-host02", "CC-INFRA", 8200, false},
		{"AST-0003", "ThinkPad X1 Carbon (admin)", "hardware", "TPX1C09", "X1 Carbon Gen 12", "Lenovo", "deployed", "", "CC-IT", 1850, true},
	}
	for _, a := range assets {
		in := cmdb.AssetInput{
			Name: a.name, Class: a.class, SerialNumber: a.serial, Model: a.model,
			Vendor: a.vendor, Status: a.status, CI: a.ci, CostCenter: a.costCenter,
			Cost: a.cost, Contract: "CT-1001",
		}
		if a.assignAdmin {
			in.AssignedTo = adminID
		}
		if _, err := svc.UpsertAsset(ctx, a.tag, in); err != nil {
			return fmt.Errorf("seed cmdb: asset %s: %w", a.tag, err)
		}
	}

	if _, err := svc.UpsertLicense(ctx, "Windows Server 2025 Datacenter", cmdb.LicenseInput{
		Publisher: "Microsoft", PartNumber: "6LA-00015", Kind: "per_core",
		Seats: 16, UsedSeats: 8, Cost: 6159,
	}); err != nil {
		return fmt.Errorf("seed cmdb: license: %w", err)
	}

	// Hang the incident history off the critical CIs: link the oldest open
	// ticket to postgres-primary so "what tickets hurt this CI" answers.
	var tktNumber string
	err := pool.QueryRow(ctx, `
		SELECT number FROM tickets WHERE tenant_id = $1 AND status NOT IN ('resolved', 'closed')
		ORDER BY created_at LIMIT 1`, tenantID).Scan(&tktNumber)
	if err == nil {
		if err := svc.LinkTicket(ctx, tktNumber, "postgres-primary"); err != nil {
			return fmt.Errorf("seed cmdb: ticket link: %w", err)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("seed cmdb: pick ticket: %w", err)
	}

	logger.Info("seeded cmdb", "tenant", tenantID, "cis", len(cis), "assets", len(assets))
	return nil
}
