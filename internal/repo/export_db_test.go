package repo

import (
	"context"
	"os"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
)

func TestTenantExportCoversEveryTenantTable(t *testing.T) {
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	rows, err := pool.Query(ctx, `
		SELECT table_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name = 'tenant_id'
		ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	tenantTables := map[string]bool{}
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tenantTables[table] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	exported := map[string]string{}
	for _, item := range exportTables {
		table := item.sourceTable()
		if previous := exported[table]; previous != "" {
			t.Errorf("tenant table %q is exported twice as %q and %q", table, previous, item.Key)
		}
		exported[table] = item.Key
		if tenantExportExclusions[table] != "" {
			t.Errorf("tenant table %q is both exported and explicitly excluded", table)
		}
	}

	for table := range tenantTables {
		if exported[table] == "" && tenantExportExclusions[table] == "" {
			t.Errorf("tenant table %q is neither exported nor explicitly excluded", table)
		}
	}
	for table, key := range exported {
		if !tenantTables[table] {
			t.Errorf("export key %q names %q, which is not a tenant-scoped table", key, table)
		}
	}
	for table, reason := range tenantExportExclusions {
		if reason == "" {
			t.Errorf("tenant export exclusion %q needs a justification", table)
		}
		if !tenantTables[table] {
			t.Errorf("tenant export exclusion %q is stale or not tenant-scoped", table)
		}
	}
	if exported["saved_views"] != "saved_views" {
		t.Error("saved_views must be included in tenant exports")
	}
}
