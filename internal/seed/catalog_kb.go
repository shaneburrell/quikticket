package seed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// seedCatalogKB installs the Day-8 demo world: a small request catalog (one
// item generating a change through the Day-7 model), a knowledge base whose
// articles make the "cannot login" acceptance query hit, and one live order
// waiting in the manager's queue. Idempotent: skips once items exist.
func seedCatalogKB(ctx context.Context, pool *pgxpool.Pool, cat *catalog.Service, kbsvc *kb.Service, tenantID string, logger *slog.Logger) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM catalog_items WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("seed catalog: count: %w", err)
	}
	if n > 0 {
		return nil
	}

	ids := map[string]string{}
	var adminID string
	err := pool.QueryRow(ctx, `
		SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).Scan(&adminID)
	if err != nil {
		return fmt.Errorf("seed catalog: admin: %w", err)
	}
	ids["admin"] = adminID
	for _, role := range []string{"requester", "manager"} {
		var id string
		err := pool.QueryRow(ctx, `
			SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
			WHERE m.tenant_id = $1 AND m.role = $2 ORDER BY u.created_at LIMIT 1`, tenantID, role).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("seed catalog: %s user: %w", role, err)
		}
		ids[role] = id
	}
	if ids["requester"] == "" {
		ids["requester"] = ids["admin"]
	}

	as := func(userID, role string) context.Context {
		actor := tenant.Actor{UserID: userID, TenantID: tenantID, Role: role,
			Email: role + "@demo.local", Name: "Seed " + role, Via: "seed"}
		c := tenant.WithActor(ctx, actor)
		c = authz.WithGrant(c, authz.GrantFor(actor, nil))
		return db.WithTenant(c, tenantID)
	}
	admin := as(ids["admin"], "admin")

	// --- catalog ---------------------------------------------------------------

	if _, err := cat.UpsertCategory(admin, "IT Support", "Day-to-day IT requests", "💻", 10); err != nil {
		return fmt.Errorf("seed catalog: category: %w", err)
	}
	if _, err := cat.UpsertCategory(admin, "Infrastructure", "Changes needing a little more care", "🏗", 20); err != nil {
		return fmt.Errorf("seed catalog: category 2: %w", err)
	}

	laptopForm, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"model": map[string]any{"type": "string", "title": "Model",
				"enum": []string{"MacBook Pro 16", "ThinkPad T14", "Dell XPS 13"}},
			"reason":     map[string]any{"type": "string", "title": "Business reason"},
			"location":   map[string]any{"type": "string", "title": "Delivery location"},
			"start_date": map[string]any{"type": "string", "title": "Needed by"},
		},
		"required": []string{"model", "reason"},
	})
	licenseForm, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"software": map[string]any{"type": "string", "title": "Software",
				"enum": []string{"Office 365", "Adobe Creative Cloud", "JetBrains All Products"}},
			"seats": map[string]any{"type": "integer", "title": "Seats"},
		},
		"required": []string{"software", "seats"},
	})
	passForm, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"visitor":  map[string]any{"type": "string", "title": "Visitor name"},
			"plate":    map[string]any{"type": "string", "title": "License plate"},
			"visit_on": map[string]any{"type": "string", "title": "Date"},
		},
		"required": []string{"visitor", "visit_on"},
	})
	fwForm, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"rule":   map[string]any{"type": "string", "title": "Rule (src → dst:port)"},
			"reason": map[string]any{"type": "string", "title": "Justification"},
		},
		"required": []string{"rule", "reason"},
	})

	laptopTasks, _ := json.Marshal([]map[string]any{
		{"desc": "Approve purchase and raise PO"},
		{"desc": "Image and enroll device in MDM"},
		{"desc": "Deliver, migrate data, decommission old device"},
	})
	licenseTasks, _ := json.Marshal([]map[string]any{
		{"desc": "Confirm budget with cost center"},
		{"desc": "Purchase keys via reseller"},
		{"desc": "Assign licenses and send activation steps"},
	})
	passTasks, _ := json.Marshal([]map[string]any{{"desc": "Print pass and hold at reception"}})

	if _, err := cat.UpsertItem(admin, "New Laptop", catalog.ItemInput{
		Category: "IT Support", Description: "A managed laptop for a new or upgraded seat (24h approval, 5d fulfillment).",
		FormSchema: laptopForm, PriceCents: 250000, CostCenter: "IT-CAPEX",
		Fulfillment: laptopTasks, Generates: "ticket", ApprovalReq: boolp(true),
	}); err != nil {
		return fmt.Errorf("seed catalog: laptop: %w", err)
	}
	if _, err := cat.UpsertItem(admin, "Software License", catalog.ItemInput{
		Category: "IT Support", Description: "Assign a paid software license to a user.",
		FormSchema: licenseForm, PriceCents: 65000, Fulfillment: licenseTasks,
		Generates: "ticket", ApprovalReq: boolp(true),
	}); err != nil {
		return fmt.Errorf("seed catalog: license: %w", err)
	}
	noAppr := false
	if _, err := cat.UpsertItem(admin, "Visitor Parking Pass", catalog.ItemInput{
		Category: "IT Support", Description: "A one-day visitor parking pass — no approval needed.",
		FormSchema: passForm, Fulfillment: passTasks, Generates: "ticket", ApprovalReq: &noAppr,
	}); err != nil {
		return fmt.Errorf("seed catalog: pass: %w", err)
	}
	if _, err := cat.UpsertItem(admin, "Firewall Rule Change", catalog.ItemInput{
		Category: "Infrastructure", Description: "Request a firewall rule through the pre-approved change model.",
		FormSchema: fwForm, Generates: "change",
		GenConfig: json.RawMessage(`{"change_model":"Firewall Rule Update"}`),
	}); err != nil {
		return fmt.Errorf("seed catalog: firewall: %w", err)
	}

	// --- knowledge base --------------------------------------------------------------

	if _, err := kbsvc.UpsertSpace(admin, "IT Handbooks", "How-to guides staff self-serve from", false); err != nil {
		return fmt.Errorf("seed kb: space: %w", err)
	}
	if _, err := kbsvc.UpsertSpace(admin, "Network Ops", "Runbooks for the platform team", false); err != nil {
		return fmt.Errorf("seed kb: space 2: %w", err)
	}

	type demoArticle struct {
		space, title, body string
		cis                []string
		types              []string
		draft              bool
	}
	for i, a := range []demoArticle{
		{space: "IT Handbooks", title: "Reset your password in self-service",
			body: "If you cannot login to the portal or VPN because your password expired, reset it in self-service:\n\n" +
				"1. Open the login page and choose **Forgot password**.\n" +
				"2. Verify with your authenticator app or recovery email.\n" +
				"3. Choose a new password (12+ characters, not reused).\n\n" +
				"Account locked after five bad attempts? Wait 15 minutes or ask the service desk to unlock it. " +
				"SSO sign-in failures follow the same flow — the account lives in the identity provider.",
			cis: []string{"auth-svc"}, types: []string{"incident", "service_request"}},
		{space: "IT Handbooks", title: "VPN troubleshooting for remote workers",
			body: "VPN cannot connect? Check in order:\n\n" +
				"1. Is the client updated to the current build?\n" +
				"2. Is your password fresh (see the password self-service article)?\n" +
				"3. Try the secondary gateway listed in the client profile.\n\n" +
				"Still down? File a ticket with the client log attached; mention whether Wi-Fi or wired.",
			types: []string{"incident"}},
		{space: "Network Ops", title: "Database failover runbook (postgres-primary)",
			body: "On a postgres-primary incident:\n\n" +
				"1. Confirm the blast radius with the service map — the portal and analytics both rest on it.\n" +
				"2. Promote the hottest replica; repoint pgbouncer; verify replication slots.\n" +
				"3. Post the incident review under the change once service is restored.\n\n" +
				"Never fail over during an open maintenance window without the change manager.",
			cis: []string{"postgres-primary"}, types: []string{"incident", "problem"}},
		{space: "IT Handbooks", title: "Onboarding checklist (draft)",
			body:  "WIP — account, laptop, license seats in one visit. Do not publish yet.",
			types: []string{"service_request"}, draft: true},
	} {
		art, err := kbsvc.CreateArticle(admin, kb.ArticleInput{
			Space: a.space, Title: a.title, Body: a.body, CIs: a.cis, TicketTypes: a.types,
		})
		if err != nil {
			return fmt.Errorf("seed kb: article %d: %w", i, err)
		}
		if a.draft {
			continue
		}
		if _, err := kbsvc.Transition(admin, art.Number, "in_review"); err != nil {
			return fmt.Errorf("seed kb: review: %w", err)
		}
		if _, err := kbsvc.Transition(admin, art.Number, "approved"); err != nil {
			return fmt.Errorf("seed kb: approve: %w", err)
		}
		if _, err := kbsvc.Transition(admin, art.Number, "published"); err != nil {
			return fmt.Errorf("seed kb: publish: %w", err)
		}
	}

	// --- a live order in the manager's queue ---------------------------------------

	if ids["requester"] != ids["admin"] {
		req := as(ids["requester"], "requester")
		form, _ := json.Marshal(map[string]any{
			"model": "ThinkPad T14", "reason": "Zoe joins marketing on Monday; her loaner died.",
			"location": "Desk 42",
		})
		if _, err := cat.Order(req, catalog.OrderInput{
			Reason: "New starter laptop",
			Items:  []catalog.OrderLine{{Item: "New Laptop", Quantity: 1, FormData: form}},
		}); err != nil {
			return fmt.Errorf("seed catalog: demo order: %w", err)
		}
	}

	logger.Info("seeded catalog + knowledge base", "tenant", tenantID, "items", 4, "articles", 4)
	return nil
}

func boolp(b bool) *bool { return &b }
