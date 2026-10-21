// Package repo holds every SQL statement in the system. Services receive a
// db.Querier and never build SQL themselves.
package repo

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Snapshot describes whether the database is migrated and seeded.
type Snapshot struct {
	Postgres    string `json:"postgres"`
	Tenants     int64  `json:"tenants"`
	Users       int64  `json:"users"`
	Memberships int64  `json:"memberships"`
	Seeded      bool   `json:"seeded"`
}

// BootStats reads cheap counts used by /api/v1/stats and the smoke tests.
func BootStats(ctx context.Context, pool *pgxpool.Pool) (Snapshot, error) {
	var s Snapshot
	if err := pool.QueryRow(ctx, "SELECT current_setting('server_version')").Scan(&s.Postgres); err != nil {
		return s, err
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tenants`).Scan(&s.Tenants); err != nil {
		return s, err
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&s.Users); err != nil {
		return s, err
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM memberships`).Scan(&s.Memberships); err != nil {
		return s, err
	}
	err := pool.QueryRow(ctx, `SELECT value FROM app_meta WHERE key = 'seeded'`).Scan(&s.Seeded)
	if err != nil {
		s.Seeded = false
	}
	return s, nil
}
