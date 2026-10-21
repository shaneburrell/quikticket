// Package export bundles one tenant's own data for download — the GDPR /
// exit-portability answer to "give me everything we have". The bundle
// inventory and honesty rules (reported truncation, masked webhook secrets)
// live in internal/repo/export.go; this package only decides who may ask.
package export

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service builds export bundles.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
}

// New wires the export service onto the shared pool.
func New(pool *pgxpool.Pool, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.Real{}
	}
	return &Service{pool: pool, clock: clk}
}

// Bundle stamps the repo payload with when it was taken.
type Bundle struct {
	ExportedAt time.Time `json:"exported_at"`
	*repo.TenantExport
}

// Tenant exports everything the actor's tenant owns. tenant:export is not
// granted to any built-in role below admin on purpose: a bundle of all
// tickets, people, mail senders and CMDB is an owner-level read.
func (s *Service) Tenant(ctx context.Context) (*Bundle, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, authz.ErrDenied{}
	}
	if err := authz.Require(ctx, authz.TenantExport); err != nil {
		return nil, err
	}
	bundle, err := repo.NewExport(s.pool).ExportTenant(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	return &Bundle{ExportedAt: s.clock.Now(), TenantExport: bundle}, nil
}
