// Package db owns the PostgreSQL connection pool, the embedded migration runner and
// the transaction helpers every repository uses.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pressly/goose/v3"

	"github.com/shaneburrell/quikticket/internal/config"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Querier is satisfied by both *pgxpool.Pool and pgx.Tx so repositories can run
// either inside or outside a transaction without caring which.
type Querier interface {
	Query(ctx context.Context, query string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, query string, args ...any) pgx.Row
	Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error)
}

// Open creates and verifies a connection pool for the configured database.
func Open(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	pc.MaxConns = cfg.DBMaxConns
	pc.MinConns = 1
	pc.MaxConnLifetime = 30 * time.Minute
	pc.MaxConnIdleTime = 5 * time.Minute
	pc.HealthCheckPeriod = 30 * time.Second
	pc.ConnConfig.RuntimeParams["application_name"] = "quikticket"
	pc.ConnConfig.RuntimeParams["timezone"] = "UTC"
	// Startup parameters are milliseconds when no unit is given. A disconnected
	// client must not leave a transaction open, and a runaway statement must
	// not hold a pool connection. Zero leaves the server default in place.
	if cfg.StatementTimeout > 0 {
		pc.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(cfg.StatementTimeout.Milliseconds(), 10)
	}
	if cfg.IdleInTxTimeout > 0 {
		pc.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = strconv.FormatInt(cfg.IdleInTxTimeout.Milliseconds(), 10)
	}

	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("connect pool: %w", err)
	}
	return pool, nil
}

// Wait blocks until the database answers or the context deadline passes. Compose and
// Kubernetes both benefit from waiting a moment instead of crash-looping on a cold DB.
func Wait(ctx context.Context, pool *pgxpool.Pool) error {
	attempts := 0
	for {
		attempts++
		if err := Ready(ctx, pool); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database not reachable after %d attempts: %w", attempts, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// Ready checks connectivity for readiness probes.
func Ready(ctx context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return err
	}
	if one != 1 {
		return errors.New("unexpected result from SELECT 1")
	}
	return nil
}

// Migrate applies goose commands (up, down, status, version) against the embedded SQL.
// goose is not concurrency-safe on one database, and CI runs test packages as parallel
// processes that each migrate the shared DB. "up" therefore takes a session-scoped
// advisory lock first; late callers see every migration already applied and no-op.
func Migrate(ctx context.Context, cfg *config.Config, command string) error {
	sqlDB, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer sqlDB.Close()

	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	if command == "up" {
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
			return fmt.Errorf("migrate lock: %w", err)
		}
		defer func() {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLockKey)
		}()
	}
	if err := goose.RunContext(ctx, command, sqlDB, "migrations"); err != nil {
		return fmt.Errorf("migrate %s: %w", command, err)
	}
	return nil
}

// migrateLockKey is an arbitrary fixed bigint no other advisory user takes ("qtic").
const migrateLockKey = 0x71746963

// MigrationNames lists the embedded migrations, used by `quikticket doctor`.
func MigrationNames() ([]string, error) {
	return fs.Glob(migrationsFS, "migrations/*.sql")
}

// IsUnique reports whether err is a Postgres unique-violation, letting callers turn
// races into friendly "already exists" answers instead of 500s.
func IsUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// IsBadText reports Postgres rejection of unrepresentable input text
// (U+0000, invalid encoding — SQLSTATE 22021). The offending bytes came from
// the caller, so domains turn this into invalid-input instead of a 500.
func IsBadText(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22021"
}

// IsNotFound reports whether err is pgx.ErrNoRows.
func IsNotFound(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}
