package db

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CommitTimeout bounds the detached commit used after request work succeeds.
// The caller's context may already be cancelled because the client hung up;
// the commit must not depend on that context.
const CommitTimeout = 10 * time.Second

// CommitContext is a short context that survives cancellation of ctx so a
// finished transaction can still commit.
func CommitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), CommitTimeout)
}

var errNoPool = errors.New("db: no pool available")

type txKey struct{}
type tenantKey struct{}

// RunInTx runs fn inside a transaction, committing on success and rolling back on
// error. Repositories receive a Querier and never know which they got.
//
// If the context already carries a transaction, fn runs on that transaction instead,
// so nested service calls enlist in the outer transaction.
func RunInTx(ctx context.Context, pool *pgxpool.Pool, fn func(q Querier) error) error {
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return fn(tx)
	}
	if pool == nil {
		return errNoPool
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		// Rollback after commit is a no-op, so this always protects us.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()

	ctx = context.WithValue(ctx, txKey{}, tx)
	if err := fn(tx); err != nil {
		return err
	}
	commitCtx, cancel := CommitContext(ctx)
	defer cancel()
	return tx.Commit(commitCtx)
}

// QuerierFrom returns the transaction bound to ctx when one exists, otherwise the pool.
func QuerierFrom(ctx context.Context, pool *pgxpool.Pool) Querier {
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return tx
	}
	return pool
}

// WithTenant marks ctx with the active tenant and returns the value for later use by
// repositories and Postgres row-level security.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, tenantKey{}, tenantID)
}

// TenantFrom extracts the tenant id placed by WithTenant.
func TenantFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(tenantKey{}).(string)
	return id, ok && id != ""
}

// RunInTenantTx begins a transaction that also sets app.tenant_id for RLS policies.
// Every tenant-scoped write path should use this.
//
// The transaction is also bound to the context handed to fn, so QuerierFrom(ctx)
// inside nested service calls (routing hooks, future modules) enlists in the same
// transaction instead of silently escaping to the pool on a second connection.
func RunInTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(ctx context.Context, q Querier) error) error {
	ctx = WithTenant(ctx, tenantID)
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return fn(ctx, tx) // already inside a transaction; join it
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return err
	}
	txCtx := context.WithValue(ctx, txKey{}, tx)
	if err := fn(txCtx, tx); err != nil {
		return err
	}
	commitCtx, cancel := CommitContext(ctx)
	defer cancel()
	return tx.Commit(commitCtx)
}
