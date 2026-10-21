package repo

import (
	"context"

	"github.com/shaneburrell/quikticket/internal/db"
)

// FeatureFlagsRoutes reads and writes per-tenant flag overrides. The rows
// are OVERLAYS only — a tenant has a row only where it deliberately chose a
// value; the registry of known flags is in code, not here.
type FeatureFlagsRoutes struct{ Q db.Querier }

// NewFeatureFlags builds the flag store.
func NewFeatureFlags(q db.Querier) *FeatureFlagsRoutes { return &FeatureFlagsRoutes{Q: q} }

// FlagOverride is one stored tenant choice.
type FlagOverride struct {
	Key     string
	Enabled bool
	Note    string
}

// ListOverrides returns every deliberate choice the tenant made.
func (r *FeatureFlagsRoutes) ListOverrides(ctx context.Context, tenantID string) ([]FlagOverride, error) {
	rows, err := r.Q.Query(ctx,
		`SELECT key, enabled, note FROM feature_flags WHERE tenant_id = $1 ORDER BY key`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FlagOverride
	for rows.Next() {
		var f FlagOverride
		if err := rows.Scan(&f.Key, &f.Enabled, &f.Note); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UpsertOverride stores (or replaces) one tenant choice.
func (r *FeatureFlagsRoutes) UpsertOverride(ctx context.Context, tenantID, key string, enabled bool, note string) error {
	_, err := r.Q.Exec(ctx,
		`INSERT INTO feature_flags (tenant_id, key, enabled, note)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (tenant_id, key) DO UPDATE
		   SET enabled = EXCLUDED.enabled, note = EXCLUDED.note, updated_at = clock_timestamp()`,
		tenantID, key, enabled, note)
	return err
}
