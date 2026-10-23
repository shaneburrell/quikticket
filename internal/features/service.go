// Package features implements per-tenant feature flags. The registry of
// what can be toggled is in code (same reviewable-diff doctrine as the authz
// role matrix); the database stores only a tenant's deliberate overrides, so
// a flag removed from code can never linger as an orphan row. Every flag
// MUST gate something real in a service — a flag that toggles nothing is
// refused by the service layer's usage and is a bug, not a feature.
package features

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Keys of the shipped flags. Add a constant + registry entry here and gate it
// at the service chokepoint that owns the feature. A registry entry that no
// service consults is a bug — the first flag gates the whole AI-assistance
// surface at every entry point that serves it (ai triage/similar/summary/
// semantic-articles, kb suggest); a would-be changes_module was dropped for
// gating nothing.
const (
	AISuggestions = "ai_suggestions"
)

// ErrUnknownFlag is returned when a Set names a flag the registry does not
// know. We never store an override for an unknown key: it could never be read
// back and would silently rot.
var ErrUnknownFlag = errors.New("unknown feature flag")

// ErrFeatureDisabled is what a gated service returns when the tenant turned
// its feature off. REST maps it to 403 feature_disabled; MCP surfaces it as
// a tool error — one refusal, two faithful voices.
var ErrFeatureDisabled = errors.New("this feature is disabled for your tenant")

// registry is the source of truth for what a tenant may toggle. Description
// tells an operator what flipping it actually does.
type flagDef struct {
	Key         string
	Description string
	Default     bool
	// Sensitive flags fail closed: a missing actor or a read error must not
	// return the default-on value.
	Sensitive bool
	// GateRoute, when non-empty, is the web surface the flag hides, so clients
	// can branch on features without hardcoding keys.
	GateRoute string
}

var registry = []flagDef{
	{Key: AISuggestions, Description: "AI assistance surfaces: triage, similar tickets, summaries, article suggestions (embedding + model calls)", Default: true, Sensitive: true, GateRoute: "/ai"},
}

// Lookup finds a flag in the registry.
func Lookup(key string) (flagDef, bool) {
	for _, f := range registry {
		if f.Key == key {
			return f, true
		}
	}
	return flagDef{}, false
}

// Service reads and writes per-tenant flag overrides.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
}

// New wires the feature service onto the shared pool.
func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool, clock: clock.Real{}} }

// WithClock swaps the clock (tests).
func (s *Service) WithClock(c clock.Clock) *Service {
	if c == nil {
		c = clock.Real{}
	}
	s.clock = c
	return s
}

func (s *Service) now() time.Time {
	if s.clock == nil {
		return clock.Real{}.Now()
	}
	return s.clock.Now()
}

// View is one flag as the caller's tenant sees it: the registry truth merged
// with whatever the tenant overrode.
type View struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Default     bool   `json:"default"`
	Enabled     bool   `json:"enabled"`
	Overridden  bool   `json:"overridden"`
	GateRoute   string `json:"gate_route,omitempty"`
}

// List returns every known flag merged with the tenant's overrides.
func (s *Service) List(ctx context.Context) ([]View, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, authz.ErrDenied{}
	}
	over, err := repo.NewFeatureFlags(s.pool).ListOverrides(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	byKey := map[string]bool{}
	for _, o := range over {
		byKey[o.Key] = o.Enabled
	}
	views := make([]View, 0, len(registry))
	for _, f := range registry {
		v := View{Key: f.Key, Description: f.Description, Default: f.Default, Enabled: f.Default, GateRoute: f.GateRoute}
		if enabled, hit := byKey[f.Key]; hit {
			v.Enabled = enabled
			v.Overridden = true
		}
		views = append(views, v)
	}
	return views, nil
}

// Enabled reports whether a flag is on for the caller's tenant. Services use
// this at their chokepoints; unknown keys are treated as enabled so a flag
// removed from code never hard-disables a working feature. Privacy-sensitive
// flags fail closed: no actor, or a database error, reports the flag off.
func (s *Service) Enabled(ctx context.Context, key string) bool {
	f, known := Lookup(key)
	if !known {
		return true
	}
	fail := f.Default
	if f.Sensitive {
		fail = false
	}
	a, ok := tenant.FromContext(ctx)
	if !ok || a.TenantID == "" {
		return fail
	}
	over, err := repo.NewFeatureFlags(s.pool).ListOverrides(ctx, a.TenantID)
	if err != nil {
		return fail
	}
	for _, o := range over {
		if o.Key == key {
			return o.Enabled
		}
	}
	return f.Default
}

// Gate is the narrow contract gated services depend on, so they never import
// this package's full surface (mirrors the ai.Semantic / visibility-oracle
// seams). nil means "no gating wired" and every feature stays on.
type Gate interface {
	Enabled(ctx context.Context, key string) bool
}

// Service itself satisfies Gate.
var _ Gate = (*Service)(nil)

// Set records (or overwrites) one tenant choice. Registry membership is
// enforced: an override for an unknown flag is refused, never stored.
func (s *Service) Set(ctx context.Context, key string, enabled bool, note string) error {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return authz.ErrDenied{}
	}
	if _, known := Lookup(key); !known {
		return ErrUnknownFlag
	}
	if err := authz.Require(ctx, authz.FeatureManage); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		if err := repo.NewFeatureFlags(q).UpsertOverride(ctx, a.TenantID, key, enabled, note); err != nil {
			return err
		}
		detail, err := json.Marshal(map[string]any{"key": key, "enabled": enabled, "note": note})
		if err != nil {
			return err
		}
		summary := fmt.Sprintf("feature %s enabled=%t", key, enabled)
		_, err = repo.NewAudit(q).AuditAppend(ctx, a.TenantID, a.UserID, a.Name, "feature.set", "feature_flag", key, summary, detail, s.now())
		if err != nil {
			return fmt.Errorf("features: audit: %w", err)
		}
		return nil
	})
}
