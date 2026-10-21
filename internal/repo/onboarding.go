package repo

import (
	"context"
	"fmt"

	"github.com/shaneburrell/quikticket/internal/db"
)

// OnboardRoutes reads the counts behind the tenant onboarding checklist.
// One honest COUNT per question the wizard asks — the checklist reflects
// reality every time it loads, so there is no "wizard completed" bit to lie.
type OnboardRoutes struct{ Q db.Querier }

// NewOnboard builds the onboarding reader.
func NewOnboard(q db.Querier) *OnboardRoutes { return &OnboardRoutes{Q: q} }

// countQuery declares one checklist probe; $1 is always the tenant.
type countQuery struct {
	Key string
	SQL string
}

var onboardCounts = []countQuery{
	{"members", `SELECT count(*) FROM memberships WHERE tenant_id = $1`},
	{"pending_invites", `SELECT count(*) FROM invites WHERE tenant_id = $1
		AND accepted_at IS NULL AND expires_at > now()`},
	{"groups", `SELECT count(*) FROM "groups" WHERE tenant_id = $1`},
	{"calendars", `SELECT count(*) FROM sla_calendars WHERE tenant_id = $1`},
	{"policies", `SELECT count(*) FROM sla_policies WHERE tenant_id = $1`},
	{"catalog_items", `SELECT count(*) FROM catalog_items WHERE tenant_id = $1`},
	{"on_call_shifts", `SELECT count(*) FROM on_call_shifts WHERE tenant_id = $1`},
	{"kb_articles", `SELECT count(*) FROM kb_articles WHERE tenant_id = $1 AND state = 'published'`},
}

// OnboardStatus is the raw truth the service decorates into a checklist.
type OnboardStatus struct {
	TenantName string
	Counts     map[string]int
}

// Status runs every probe for one tenant.
func (r *OnboardRoutes) Status(ctx context.Context, tenantID string) (*OnboardStatus, error) {
	out := &OnboardStatus{Counts: map[string]int{}}
	if err := r.Q.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1`, tenantID).
		Scan(&out.TenantName); err != nil {
		return nil, fmt.Errorf("repo: onboarding tenant: %w", err)
	}
	for _, q := range onboardCounts {
		var n int
		if err := r.Q.QueryRow(ctx, q.SQL, tenantID).Scan(&n); err != nil {
			return nil, fmt.Errorf("repo: onboarding %s: %w", q.Key, err)
		}
		out.Counts[q.Key] = n
	}
	return out, nil
}
