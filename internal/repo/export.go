package repo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Tenant-wide export (GDPR / exit-portability): every row the tenant's work
// actually consists of, in one JSON bundle. Deliberate exclusions are declared
// in tenantExportExclusions and guarded against schema drift by a database test.
// Webhook signing secrets and invitation token hashes never leave.

// exportCap bounds any single table so one huge tickets history cannot make
// the response unbounded; truncation is reported, never silent.
const exportCap = 5000

// ExportRoutes reads the tenant bundle.
type ExportRoutes struct{ Q db.Querier }

// NewExport builds the export reader.
func NewExport(q db.Querier) *ExportRoutes { return &ExportRoutes{Q: q} }

// exportTable declares one slice of the bundle; SQL must filter by $1 = tenant.
type exportTable struct {
	Key string
	SQL string
}

var exportSourceAliases = map[string]string{
	"members":      "memberships",
	"custom_roles": "roles",
}

func (t exportTable) sourceTable() string {
	if table := exportSourceAliases[t.Key]; table != "" {
		return table
	}
	return t.Key
}

// tenantExportExclusions is the explicit allowlist of tenant-scoped tables that
// do not belong in a portability bundle. Credential tables are excluded rather
// than exported with partial columns: even hashed session/API-token material and
// CSRF state are operational secrets, not tenant content.
var tenantExportExclusions = map[string]string{
	"api_tokens":              "credential table containing bearer-token hashes and scopes",
	"sessions":                "credential table containing session and CSRF hashes",
	"auth_attempts":           "authentication lockout security state",
	"auth_audit":              "authentication security telemetry",
	"audit_log":               "tamper-evident audit trail has its own verified export",
	"audit_chain":             "tamper-evident audit chain head",
	"audit_purges":            "tamper-evident audit purge receipts",
	"ai_embeddings":           "derived vectors can be regenerated from source content",
	"ai_embed_failures":       "operational embed retry state; regenerated when the source changes",
	"ticket_reply_tokens":     "inbound reply capability; minted again on the next outbound notice",
	"catalog_counters":        "internal sequence allocator",
	"change_counters":         "internal sequence allocator",
	"kb_counters":             "internal sequence allocator",
	"problem_counters":        "internal sequence allocator",
	"idempotency_keys":        "HTTP replay plumbing",
	"mcp_tool_calls":          "MCP operational telemetry",
	"notification_deliveries": "worker retry queue",
	"outbox_events":           "cross-tenant worker queue",
	"webhook_deliveries":      "worker retry queue",
}

var exportTables = []exportTable{
	{"members", `SELECT m.role, u.email::text AS email, u.display_name, m.created_at
		FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.tenant_id = $1 ORDER BY u.email`},
	{"invites", `SELECT id, tenant_id, email, role, invited_by, accepted_at, expires_at, created_at
		FROM invites WHERE tenant_id = $1 ORDER BY created_at`},

	{"ticket_types", `SELECT * FROM ticket_types WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_statuses", `SELECT * FROM ticket_statuses WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_transitions", `SELECT * FROM ticket_transitions WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_fields", `SELECT * FROM ticket_fields WHERE tenant_id = $1 ORDER BY id`},
	{"tickets", `SELECT * FROM tickets WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_comments", `SELECT * FROM ticket_comments WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_ratings", `SELECT * FROM ticket_ratings WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_activities", `SELECT * FROM ticket_activities WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_attachments", `SELECT * FROM ticket_attachments WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_participants", `SELECT * FROM ticket_participants WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_links", `SELECT * FROM ticket_links WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_ci_links", `SELECT * FROM ticket_ci_links WHERE tenant_id = $1 ORDER BY ticket_id, ci_id`},
	{"ticket_counters", `SELECT * FROM ticket_counters WHERE tenant_id = $1 ORDER BY ticket_type_id`},
	{"macros", `SELECT * FROM macros WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_checklist_items", `SELECT * FROM ticket_checklist_items WHERE tenant_id = $1 ORDER BY id`},
	{"ticket_time_entries", `SELECT * FROM ticket_time_entries WHERE tenant_id = $1 ORDER BY id`},

	{"groups", `SELECT * FROM "groups" WHERE tenant_id = $1 ORDER BY id`},
	{"group_members", `SELECT * FROM group_members WHERE tenant_id = $1 ORDER BY group_id, user_id`},
	{"queues", `SELECT * FROM queues WHERE tenant_id = $1 ORDER BY id`},
	{"routing_rules", `SELECT * FROM routing_rules WHERE tenant_id = $1 ORDER BY id`},
	{"automation_rules", `SELECT * FROM automation_rules WHERE tenant_id = $1 ORDER BY id`},
	{"automation_runs", `SELECT * FROM automation_runs WHERE tenant_id = $1 ORDER BY id`},
	{"rule_executions", `SELECT * FROM rule_executions WHERE tenant_id = $1 ORDER BY id`},
	{"on_call_shifts", `SELECT * FROM on_call_shifts WHERE tenant_id = $1 ORDER BY starts_at`},

	{"sla_calendars", `SELECT * FROM sla_calendars WHERE tenant_id = $1 ORDER BY id`},
	{"calendar_exceptions", `SELECT * FROM calendar_exceptions WHERE tenant_id = $1 ORDER BY day`},
	{"sla_policies", `SELECT * FROM sla_policies WHERE tenant_id = $1 ORDER BY id`},
	{"sla_timers", `SELECT * FROM sla_timers WHERE tenant_id = $1 ORDER BY ticket_id`},
	{"sla_events", `SELECT * FROM sla_events WHERE tenant_id = $1 ORDER BY id`},

	{"ci_types", `SELECT * FROM ci_types WHERE tenant_id = $1 ORDER BY id`},
	{"configuration_items", `SELECT * FROM configuration_items WHERE tenant_id = $1 ORDER BY id`},
	{"ci_relationships", `SELECT * FROM ci_relationships WHERE tenant_id = $1 ORDER BY id`},
	{"assets", `SELECT * FROM assets WHERE tenant_id = $1 ORDER BY id`},
	{"asset_custody_log", `SELECT * FROM asset_custody_log WHERE tenant_id = $1 ORDER BY id`},
	{"licenses", `SELECT * FROM licenses WHERE tenant_id = $1 ORDER BY id`},
	{"license_allocations", `SELECT * FROM license_allocations WHERE tenant_id = $1 ORDER BY license_id, user_id`},
	{"contracts", `SELECT * FROM contracts WHERE tenant_id = $1 ORDER BY id`},
	{"business_services", `SELECT * FROM business_services WHERE tenant_id = $1 ORDER BY id`},

	{"kb_spaces", `SELECT * FROM kb_spaces WHERE tenant_id = $1 ORDER BY id`},
	{"kb_articles", `SELECT * FROM kb_articles WHERE tenant_id = $1 ORDER BY id`},
	{"kb_article_versions", `SELECT * FROM kb_article_versions WHERE tenant_id = $1 ORDER BY id`},
	{"kb_views", `SELECT * FROM kb_views WHERE tenant_id = $1 ORDER BY id`},
	{"kb_votes", `SELECT * FROM kb_votes WHERE tenant_id = $1 ORDER BY article_id, user_id`},

	{"change_models", `SELECT * FROM change_models WHERE tenant_id = $1 ORDER BY id`},
	{"changes", `SELECT * FROM changes WHERE tenant_id = $1 ORDER BY id`},
	{"approval_requests", `SELECT * FROM approval_requests WHERE tenant_id = $1 ORDER BY id`},
	{"approval_steps", `SELECT * FROM approval_steps WHERE tenant_id = $1 ORDER BY id`},
	{"approval_decisions", `SELECT * FROM approval_decisions WHERE tenant_id = $1 ORDER BY id`},
	{"change_ci_links", `SELECT * FROM change_ci_links WHERE tenant_id = $1 ORDER BY change_id, ci_id`},
	{"change_audit", `SELECT * FROM change_audit WHERE tenant_id = $1 ORDER BY id`},
	{"releases", `SELECT * FROM releases WHERE tenant_id = $1 ORDER BY id`},
	{"maintenance_windows", `SELECT * FROM maintenance_windows WHERE tenant_id = $1 ORDER BY id`},
	{"change_freeze_windows", `SELECT * FROM change_freeze_windows WHERE tenant_id = $1 ORDER BY id`},

	{"problem_records", `SELECT * FROM problem_records WHERE tenant_id = $1 ORDER BY id`},
	{"problem_ticket_links", `SELECT * FROM problem_ticket_links WHERE tenant_id = $1 ORDER BY problem_id, ticket_id`},
	{"incident_declarations", `SELECT * FROM incident_declarations WHERE tenant_id = $1 ORDER BY id`},
	{"incident_comms", `SELECT * FROM incident_comms WHERE tenant_id = $1 ORDER BY id`},
	{"incident_subscribers", `SELECT * FROM incident_subscribers WHERE tenant_id = $1 ORDER BY ticket_id, user_id`},
	{"monitoring_alerts", `SELECT * FROM monitoring_alerts WHERE tenant_id = $1 ORDER BY id`},

	{"catalog_categories", `SELECT * FROM catalog_categories WHERE tenant_id = $1 ORDER BY id`},
	{"catalog_items", `SELECT * FROM catalog_items WHERE tenant_id = $1 ORDER BY id`},
	{"catalog_orders", `SELECT * FROM catalog_orders WHERE tenant_id = $1 ORDER BY id`},
	{"catalog_order_items", `SELECT * FROM catalog_order_items WHERE tenant_id = $1 ORDER BY id`},
	{"catalog_audit", `SELECT * FROM catalog_audit WHERE tenant_id = $1 ORDER BY id`},

	{"notification_prefs", `SELECT * FROM notification_prefs WHERE tenant_id = $1 ORDER BY user_id`},
	{"notifications", `SELECT * FROM notifications WHERE tenant_id = $1 ORDER BY id`},
	{"webhook_endpoints", `SELECT * FROM webhook_endpoints WHERE tenant_id = $1 ORDER BY id`},
	{"email_ingestions", `SELECT * FROM email_ingestions WHERE tenant_id = $1 ORDER BY created_at`},
	{"ai_triage_log", `SELECT * FROM ai_triage_log WHERE tenant_id = $1 ORDER BY id`},
	{"feature_flags", `SELECT * FROM feature_flags WHERE tenant_id = $1 ORDER BY key`},
	{"saved_views", `SELECT * FROM saved_views WHERE tenant_id = $1 ORDER BY id`},
	{"custom_roles", `SELECT * FROM roles WHERE tenant_id = $1 ORDER BY name`},
}

// TenantExport is the bundle. Data holds every slice (keyed as declared),
// Counts the honest row tallies, Truncated the slices that hit the cap, and
// Sanitized what was deliberately withheld — an export that silently edits
// itself is worse than one that says what it did.
type TenantExport struct {
	Tenant    map[string]any              `json:"tenant"`
	Data      map[string][]map[string]any `json:"data"`
	Counts    map[string]int              `json:"counts"`
	Truncated []string                    `json:"truncated,omitempty"`
	Sanitized []string                    `json:"sanitized"`
	Cap       int                         `json:"row_cap"`
}

// ExportTenant reads every declared slice for one tenant. jsonb arrives as
// []byte and is decoded so bundles stay readable; binary that is not valid
// UTF-8 is base64-marked rather than corrupted.
func (r *ExportRoutes) ExportTenant(ctx context.Context, tenantID string) (*TenantExport, error) {
	pool, ok := r.Q.(*pgxpool.Pool)
	if !ok {
		return r.exportTenant(ctx, r.Q, tenantID)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("repo: export begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	out, err := r.exportTenant(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	commitCtx, cancel := db.CommitContext(ctx)
	defer cancel()
	if err := tx.Commit(commitCtx); err != nil {
		return nil, fmt.Errorf("repo: export commit: %w", err)
	}
	return out, nil
}

func (r *ExportRoutes) exportTenant(ctx context.Context, q db.Querier, tenantID string) (*TenantExport, error) {
	out := &TenantExport{
		Tenant: map[string]any{},
		Data:   map[string][]map[string]any{},
		Counts: map[string]int{},
		Sanitized: []string{
			"webhook_endpoints.secret replaced by has_secret — signing secrets never leave",
			"invites.token_hash omitted — invitation credentials never leave",
		},
		Cap: exportCap,
	}
	var slug, name, prefix string
	if err := q.QueryRow(ctx,
		`SELECT slug, name, ticket_prefix FROM tenants WHERE id = $1`, tenantID).
		Scan(&slug, &name, &prefix); err != nil {
		return nil, fmt.Errorf("repo: export tenant: %w", err)
	}
	out.Tenant = map[string]any{"slug": slug, "name": name, "ticket_prefix": prefix}

	for _, t := range exportTables {
		rows, err := q.Query(ctx, t.SQL, tenantID)
		if err != nil {
			return nil, fmt.Errorf("repo: export %s: %w", t.Key, err)
		}
		cols := rows.FieldDescriptions()
		items := []map[string]any{}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, fmt.Errorf("repo: export %s scan: %w", t.Key, err)
			}
			row := make(map[string]any, len(cols))
			for i, c := range cols {
				row[c.Name] = normalizeExportValue(vals[i])
			}
			if t.Key == "webhook_endpoints" {
				maskWebhookSecret(row)
			}
			items = append(items, row)
			if len(items) >= exportCap {
				out.Truncated = append(out.Truncated, t.Key)
				break // honest: stop reading, say so
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		out.Data[t.Key] = items
		out.Counts[t.Key] = len(items)
	}
	return out, nil
}

// normalizeExportValue keeps pgx natives json-friendly: jsonb []byte decodes,
// other bytes become marked base64 instead of a surprise-encoded string.
func normalizeExportValue(v any) any {
	switch b := v.(type) {
	case nil:
		return nil
	case []byte:
		var j any
		if json.Unmarshal(b, &j) == nil {
			return j
		}
		if utf8.Valid(b) {
			return string(b)
		}
		return "base64:" + base64.StdEncoding.EncodeToString(b)
	default:
		return v
	}
}

func maskWebhookSecret(row map[string]any) {
	secret, _ := row["secret"].(string)
	row["has_secret"] = secret != ""
	delete(row, "secret")
}
