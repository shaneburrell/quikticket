package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/shaneburrell/quikticket/internal/config"
)

// Migrations are proven against a throwaway database created on the same server as
// QUIK_DATABASE_URL so developer data is never touched.
func adminDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	return dsn
}

// scratchPrefix marks every database the migration tests are allowed to destroy.
const scratchPrefix = "qt_migrate_test_"

// scratchName is per process so parallel worktrees sharing one Postgres server never
// drop each other's scratch database mid-run.
func scratchName() string { return fmt.Sprintf("%s%d", scratchPrefix, os.Getpid()) }

// scratchDSN drops and recreates a private database and returns its DSN. It refuses to
// return anything that still points at the caller's own database: a previous version of
// this helper silently kept the original database name and wiped dev data.
func scratchDSN(t *testing.T) string {
	t.Helper()
	ctx := context.Background()

	base, err := url.Parse(adminDSN(t))
	if err != nil {
		t.Fatalf("parse QUIK_DATABASE_URL: %v", err)
	}
	if !strings.Contains(base.Path, "/") {
		t.Fatalf("QUIK_DATABASE_URL does not look like a postgres URL: %s", base)
	}

	name := scratchName()
	original := base.Path
	base.Path = "/" + name
	scratch := base.String()
	if scratch == adminDSN(t) || !strings.Contains(scratch, name) {
		t.Fatalf("refusing to run migration tests: scratch DSN resolved to %s", redact(scratch))
	}
	if base.Path == original {
		t.Fatal("scratch DSN is identical to the developer database")
	}

	admin, err := url.Parse(scratch)
	if err != nil {
		t.Fatal(err)
	}
	admin.Path = "/postgres"

	conn, err := pgx.Connect(ctx, admin.String())
	if err != nil {
		t.Skipf("cannot reach the postgres admin database: %v", err)
	}
	defer conn.Close(context.Background())

	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Skipf("cannot drop scratch database: %v", err)
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Skipf("cannot create scratch database: %v", err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), admin.String())
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
			_ = c.Close(context.Background())
		}
	})
	return scratch
}

// downTo reverts every migration newer than version, one Down at a time.
func downTo(t *testing.T, cfg *config.Config, version int64) {
	t.Helper()
	sqlDB, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(context.Background(), sqlDB, "migrations", version); err != nil {
		t.Fatalf("migrate down-to %d: %v", version, err)
	}
}

func redact(dsn string) string {
	if u, err := url.Parse(dsn); err == nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.User(u.User.Username())
		}
		return u.String()
	}
	return "<unparseable dsn>"
}

func cfgFor(t *testing.T, dsn string) *config.Config {
	t.Helper()
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMigrationsUpThenDown(t *testing.T) {
	ctx := context.Background()
	cfg := cfgFor(t, scratchDSN(t))

	if err := Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	// Applying again must be a no-op: every API start re-runs migrations.
	if err := Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate up (second run): %v", err)
	}

	pool, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Hard guard: never let a destructive migration step touch a non-scratch database.
	var dbname string
	if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&dbname); err != nil {
		t.Fatal(err)
	}
	if dbname != scratchName() || !strings.HasPrefix(dbname, scratchPrefix) {
		t.Fatalf("migration tests must run against the scratch database, got %q", dbname)
	}

	for _, table := range []string{"tenants", "users", "memberships", "app_meta"} {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_name = $1)`, table).Scan(&exists)
		if err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table %s missing after migrate up", table)
		}
	}

	// Extensions the app relies on must actually be installed.
	for _, ext := range []string{"vector", "pg_trgm", "citext"} {
		var installed bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = $1)`, ext).Scan(&installed); err != nil {
			t.Fatal(err)
		}
		if !installed {
			t.Errorf("extension %s not installed", ext)
		}
	}

	// uuidv7 must exist: Postgres 18 is a hard requirement, not a suggestion.
	var hasUUIDv7 bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_proc WHERE proname = 'uuidv7')`).Scan(&hasUUIDv7); err != nil {
		t.Fatal(err)
	}
	if !hasUUIDv7 {
		t.Error("uuidv7() missing: this database is not Postgres 18+")
	}

	// Migrations newer than 0031 carry their own up/down tests; the final `reset` below
	// still proves their Down sections. Rewind to 0031 so the step-by-step checks start
	// from a fixed point instead of breaking every time a migration is added.
	downTo(t, cfg, 31)

	// `goose down` reverts exactly one migration, which is what an operator
	// rolling back step by step expects. Newest first: 0031 (alerts/status/freezes/itam),
	// 0030 (automations/traces), 0029 (macros/checklists/time), 0028 (ticket merge),
	// 0027 (comment vector split), 0026 (saved_views grant repair), 0025 (saved views),
	// 0024 (muted kinds), then 0023 (password resets and authenticators).
	var alertsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'monitoring_alerts'`).Scan(&alertsTable); err != nil {
		t.Fatal(err)
	}
	if alertsTable != 1 {
		t.Fatalf("monitoring_alerts table missing after migrate up: count=%d", alertsTable)
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0031): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'monitoring_alerts'`).Scan(&alertsTable); err != nil {
		t.Fatal(err)
	}
	if alertsTable != 0 {
		t.Fatalf("monitoring_alerts table survived migrate down (0031): count=%d", alertsTable)
	}

	var autoRulesTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'automation_rules'`).Scan(&autoRulesTable); err != nil {
		t.Fatal(err)
	}
	if autoRulesTable != 1 {
		t.Fatalf("automation_rules table missing after migrate up: count=%d", autoRulesTable)
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0030): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'automation_rules'`).Scan(&autoRulesTable); err != nil {
		t.Fatal(err)
	}
	if autoRulesTable != 0 {
		t.Errorf("automation_rules table still present after rolling back 0030: count=%d", autoRulesTable)
	}

	var macrosTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'macros'`).Scan(&macrosTable); err != nil {
		t.Fatal(err)
	}
	if macrosTable != 1 {
		t.Fatalf("macros table missing after migrate up: count=%d", macrosTable)
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0029): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'macros'`).Scan(&macrosTable); err != nil {
		t.Fatal(err)
	}
	if macrosTable != 0 {
		t.Errorf("macros table still present after rolling back 0029: count=%d", macrosTable)
	}

	var mergedIntoCol int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'tickets' AND column_name = 'merged_into_id'`).Scan(&mergedIntoCol); err != nil {
		t.Fatal(err)
	}
	if mergedIntoCol != 1 {
		t.Fatalf("tickets.merged_into_id missing after migrate up: count=%d", mergedIntoCol)
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0028): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'tickets' AND column_name = 'merged_into_id'`).Scan(&mergedIntoCol); err != nil {
		t.Fatal(err)
	}
	if mergedIntoCol != 0 {
		t.Errorf("tickets.merged_into_id still present after rolling back 0028: count=%d", mergedIntoCol)
	}

	var internalVecCol int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'tickets' AND column_name = 'internal_comment_vector'`).Scan(&internalVecCol); err != nil {
		t.Fatal(err)
	}
	if internalVecCol != 1 {
		t.Fatal("up 0027 must add tickets.internal_comment_vector")
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0027): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'tickets' AND column_name = 'internal_comment_vector'`).Scan(&internalVecCol); err != nil {
		t.Fatal(err)
	}
	if internalVecCol != 0 {
		t.Fatal("down 0027 must drop tickets.internal_comment_vector")
	}
	var savedViews int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'saved_views'`).Scan(&savedViews); err != nil {
		t.Fatal(err)
	}
	if savedViews != 1 {
		t.Fatal("up 0025 must create saved_views")
	}
	var savedViewPolicy int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies
		 WHERE schemaname = 'public' AND tablename = 'saved_views'
		   AND policyname = 'tenant_isolation'`).Scan(&savedViewPolicy); err != nil {
		t.Fatal(err)
	}
	if savedViewPolicy != 1 {
		t.Fatal("up 0025 must protect saved_views with tenant_isolation")
	}
	var savedViewsSelect bool
	if err := pool.QueryRow(ctx,
		`SELECT has_table_privilege('quikticket_app', 'public.saved_views'::text, 'SELECT')`).Scan(&savedViewsSelect); err != nil {
		t.Fatal(err)
	}
	if !savedViewsSelect {
		t.Fatal("up 0025/0026 must grant quikticket_app SELECT on saved_views")
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0026): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'saved_views'`).Scan(&savedViews); err != nil {
		t.Fatal(err)
	}
	if savedViews != 1 {
		t.Fatal("down 0026 must leave saved_views in place")
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0025): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'saved_views'`).Scan(&savedViews); err != nil {
		t.Fatal(err)
	}
	if savedViews != 0 {
		t.Error("down 0025 must drop saved_views")
	}
	var mutedCol int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'notification_prefs' AND column_name = 'muted_kinds'`).Scan(&mutedCol); err != nil {
		t.Fatal(err)
	}
	if mutedCol != 1 {
		t.Fatal("up 0024 must add notification_prefs.muted_kinds")
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0024): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'notification_prefs' AND column_name = 'muted_kinds'`).Scan(&mutedCol); err != nil {
		t.Fatal(err)
	}
	if mutedCol != 0 {
		t.Error("down 0024 must drop notification_prefs.muted_kinds")
	}
	var identityExtras int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name IN ('password_resets', 'auth_factors')`).Scan(&identityExtras); err != nil {
		t.Fatal(err)
	}
	if identityExtras != 2 {
		t.Fatalf("up 0023 must create password_resets and auth_factors, found %d", identityExtras)
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0023): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name IN ('password_resets', 'auth_factors')`).Scan(&identityExtras); err != nil {
		t.Fatal(err)
	}
	if identityExtras != 0 {
		t.Error("down 0023 must drop password_resets and auth_factors")
	}
	// Down (0022: one pending approval) drops only the partial unique index;
	// approval_requests and its RLS stay.
	var onePending int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname = 'public' AND indexname = 'approval_requests_one_pending_idx'`).Scan(&onePending); err != nil {
		t.Fatal(err)
	}
	if onePending != 1 {
		t.Fatal("up 0022 must create approval_requests_one_pending_idx")
	}
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0022): %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname = 'public' AND indexname = 'approval_requests_one_pending_idx'`).Scan(&onePending); err != nil {
		t.Fatal(err)
	}
	if onePending != 0 {
		t.Error("down 0022 must drop approval_requests_one_pending_idx")
	}
	// Down #2 (0021: per-voter KB votes) drops the votes
	// table; the kb_articles counters it feeds are untouched.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0021): %v", err)
	}
	var kbVotesLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name = 'kb_votes'`).Scan(&kbVotesLeft); err != nil {
		t.Fatal(err)
	}
	if kbVotesLeft != 0 {
		t.Error("down 0021 must drop kb_votes")
	}
	// Down #2 (0020: trigram indexes) drops the search
	// indexes — pure index migration, no data downstream can depend on it.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0020): %v", err)
	}
	var trgmLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname='public' AND indexname LIKE '%_trgm_idx'
		   AND tablename IN ('configuration_items','assets','changes','kb_articles')`).Scan(&trgmLeft); err != nil {
		t.Fatal(err)
	}
	if trgmLeft != 0 {
		t.Errorf("down 0020 must drop every trigram search index, %d remain", trgmLeft)
	}
	// Down (0019: feature flags) drops the overlay
	// table; the registry lives in code, so nothing else may depend on it.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0019): %v", err)
	}
	var d19Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name = 'feature_flags'`).Scan(&d19Left); err != nil {
		t.Fatal(err)
	}
	if d19Left != 0 {
		t.Error("down 0019 must drop feature_flags")
	}
	// Down (0018: inbound e-mail ledger) drops the ledger.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0018): %v", err)
	}
	var d18Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name = 'email_ingestions'`).Scan(&d18Left); err != nil {
		t.Fatal(err)
	}
	if d18Left != 0 {
		t.Error("down 0018 must drop email_ingestions")
	}
	// Down (0017: chat platforms) removes the column.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0017): %v", err)
	}
	var d17Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'webhook_endpoints' AND column_name = 'platform'`).Scan(&d17Left); err != nil {
		t.Fatal(err)
	}
	if d17Left != 0 {
		t.Error("down 0017 must drop webhook_endpoints.platform")
	}
	// Down (0016: on-call shifts) drops the shifts table outright.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0016): %v", err)
	}
	var d16Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name = 'on_call_shifts'`).Scan(&d16Left); err != nil {
		t.Fatal(err)
	}
	if d16Left != 0 {
		t.Error("down 0016 must drop on_call_shifts")
	}
	// Down (0015: problems + major incidents) drops the Day-14 tables
	// and the kb kind column — nothing from it may linger.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0015): %v", err)
	}
	var d14Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN ('problem_records','problem_counters','problem_ticket_links','incident_declarations','incident_comms')`).Scan(&d14Left); err != nil {
		t.Fatal(err)
	}
	if d14Left != 0 {
		t.Errorf("down 0015 must drop all problem/incident tables, %d remain", d14Left)
	}
	var kindLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'kb_articles' AND column_name = 'kind'`).Scan(&kindLeft); err != nil {
		t.Fatal(err)
	}
	if kindLeft != 0 {
		t.Error("down 0015 must drop kb_articles.kind")
	}
	// Down (0014: RLS backstop semantics) must put the strict 0011
	// predicate back on every policy — a bound GUC with no passthrough.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0014): %v", err)
	}
	var passthroughLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid
		 WHERE p.polname = 'tenant_isolation'
		   AND pg_get_expr(p.polqual, c.oid)::text LIKE '%IS NULL%'`).Scan(&passthroughLeft); err != nil {
		t.Fatal(err)
	}
	if passthroughLeft != 0 {
		t.Errorf("down 0014 must restore the strict policy on all tables, %d still carry the passthrough", passthroughLeft)
	}
	// Down (0013: notifications entity rename) reverts the column to
	// ticket_id with the original FK; everything older (the audit trail,
	// 0011's RLS policies, 0010's ratings) must survive intact.
	if err := Migrate(ctx, cfg, "down"); err != nil {
		t.Fatalf("migrate down (0013): %v", err)
	}
	var entityLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'notifications' AND column_name = 'ticket_id'`).Scan(&entityLeft); err != nil {
		t.Fatal(err)
	}
	if entityLeft != 1 {
		t.Errorf("migrate down must restore notifications.ticket_id, found %d", entityLeft)
	}
	var auditLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN ('audit_log','audit_chain','audit_purges')`).Scan(&auditLeft); err != nil {
		t.Fatal(err)
	}
	if auditLeft != 3 {
		t.Errorf("one step down must not touch the Day 11 audit trail, found %d tables", auditLeft)
	}
	var policyLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE policyname = 'tenant_isolation'`).Scan(&policyLeft); err != nil {
		t.Fatal(err)
	}
	if policyLeft < 50 {
		t.Errorf("one step down must not touch the Day 11 RLS policies, found %d", policyLeft)
	}
	var day10Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name = 'ticket_ratings'`).Scan(&day10Left); err != nil {
		t.Fatal(err)
	}
	if day10Left != 1 {
		t.Errorf("one step down must not touch the Day 10 ratings schema, found %d of 1 tables", day10Left)
	}
	var day9Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('idempotency_keys','mcp_tool_calls')`).Scan(&day9Left); err != nil {
		t.Fatal(err)
	}
	if day9Left != 2 {
		t.Errorf("one step down must not touch the Day 9 hardening schema, found %d of 2 tables", day9Left)
	}
	var day8Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('catalog_categories','catalog_items','catalog_counters','catalog_orders',
		    'catalog_order_items','catalog_audit','kb_spaces','kb_articles',
		    'kb_article_versions','kb_views','kb_counters','ai_embeddings','ai_triage_log')`).Scan(&day8Left); err != nil {
		t.Fatal(err)
	}
	if day8Left != 13 {
		t.Errorf("one step down must not touch the Day 8 schema, found %d of 13 tables", day8Left)
	}
	var day7Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('approval_requests','approval_steps','approval_decisions','change_models',
		    'releases','changes','change_ci_links','change_audit','change_counters')`).Scan(&day7Left); err != nil {
		t.Fatal(err)
	}
	if day7Left != 9 {
		t.Errorf("one step down must not touch the Day 7 change schema, found %d of 9 tables", day7Left)
	}
	var day6Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('ci_types','configuration_items','ci_relationships','business_services',
		    'maintenance_windows','assets','contracts','licenses','ticket_ci_links')`).Scan(&day6Left); err != nil {
		t.Fatal(err)
	}
	if day6Left != 9 {
		t.Errorf("one step down must not touch the Day 6 CMDB schema, found %d of 9 tables", day6Left)
	}
	var day5Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('sla_calendars','calendar_exceptions','sla_policies','sla_timers','sla_events')`).Scan(&day5Left); err != nil {
		t.Fatal(err)
	}
	if day5Left != 5 {
		t.Errorf("one step down must not touch the Day 5 SLA schema, found %d of 5 tables", day5Left)
	}
	var day4Left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN
		   ('groups','group_members','queues','routing_rules','notifications',
		    'notification_prefs','notification_deliveries','webhook_endpoints','webhook_deliveries')`).Scan(&day4Left); err != nil {
		t.Fatal(err)
	}
	if day4Left != 9 {
		t.Errorf("one step down must not touch Day 4 routing/notify, found %d of 9 tables", day4Left)
	}
	var ticketsLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name LIKE 'ticket%'`).Scan(&ticketsLeft); err != nil {
		t.Fatal(err)
	}
	if ticketsLeft == 0 {
		t.Error("one step down must not touch the older ticket schema")
	}
	var olderLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN ('roles','sessions','api_tokens','invites','auth_audit')`).Scan(&olderLeft); err != nil {
		t.Fatal(err)
	}
	if olderLeft != 5 {
		t.Errorf("one step down must not touch older migrations, found %d identity tables", olderLeft)
	}
	var coreLeft int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN ('tenants','users','memberships')`).Scan(&coreLeft); err != nil {
		t.Fatal(err)
	}
	if coreLeft != 3 {
		t.Errorf("one step down should leave the base schema intact, found %d core tables", coreLeft)
	}

	// `goose reset` reverts everything.
	if err := Migrate(ctx, cfg, "reset"); err != nil {
		t.Fatalf("migrate reset: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema='public' AND table_name IN ('tenants','users','memberships','app_meta')`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("migrate reset left %d core tables behind", left)
	}
}

// TestRLSPolicyCoverage guards both policy and runtime-role privilege drift.
func TestRLSPolicyCoverage(t *testing.T) {
	ctx := context.Background()
	dsn := adminDSN(t)
	if err := Migrate(ctx, cfgFor(t, dsn), "up"); err != nil {
		t.Fatalf("migrate before RLS coverage check: %v", err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Skipf("postgres unreachable: %v", err)
	}
	defer c.Close(ctx)

	protected := map[string]bool{}
	for _, table := range protectedTables(t, c) {
		protected[table] = true
	}
	if len(protected) < 40 {
		t.Fatalf("only %d tenant_isolation policies; migration 0011 not applied?", len(protected))
	}

	for _, table := range tenantTables(t, c) {
		if !protected[table] && rlsExcluded[table] == "" {
			t.Errorf("table %q has tenant_id but neither a tenant_isolation policy nor an exclusion justification", table)
		}
		if protected[table] {
			var canSelect bool
			if err := c.QueryRow(ctx,
				`SELECT has_table_privilege('quikticket_app', format('public.%I', $1::text), 'SELECT')`,
				table).Scan(&canSelect); err != nil {
				t.Fatalf("check quikticket_app privilege on %s: %v", table, err)
			}
			if !canSelect {
				t.Errorf("table %q has tenant_isolation but quikticket_app lacks SELECT", table)
			}
		}
	}
	for table := range protected {
		if rlsExcluded[table] != "" {
			t.Errorf("table %q is on the exclusion list but got a policy anyway", table)
		}
	}

	var savedViewsCRUD bool
	if err := c.QueryRow(ctx, `
		SELECT bool_and(has_table_privilege(
			'quikticket_app',
			'public.saved_views',
			privilege
		))
		FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE']) AS privilege`).
		Scan(&savedViewsCRUD); err != nil {
		t.Fatalf("check saved_views privileges: %v", err)
	}
	if !savedViewsCRUD {
		t.Error("quikticket_app needs SELECT, INSERT, UPDATE, and DELETE on saved_views")
	}
}

func TestMigrateRejectsUnknownCommand(t *testing.T) {
	cfg := cfgFor(t, adminDSN(t))
	err := Migrate(context.Background(), cfg, "obliterate")
	if err == nil {
		t.Fatal("expected an error for an unknown goose command")
	}
	if !strings.Contains(err.Error(), "obliterate") {
		t.Errorf("error should name the bad command: %v", err)
	}
}

func TestMigrationFilesEmbedded(t *testing.T) {
	names, err := MigrationNames()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no migrations embedded: check the go:embed pattern")
	}
	if !strings.Contains(names[0], "0001") {
		t.Errorf("first migration should be 0001, got %q", names[0])
	}
}

func TestErrorHelpers(t *testing.T) {
	if IsUnique(errNoRowsForTest()) {
		t.Error("ErrNoRows must not be treated as a unique violation")
	}
	if !IsNotFound(pgx.ErrNoRows) {
		t.Error("pgx.ErrNoRows must be reported as not found")
	}
}

func errNoRowsForTest() error { return pgx.ErrNoRows }

// TestWS2MigrationsUpDown covers 0032 and anything after it. TestMigrationsUpThenDown
// rewinds to 0031 on purpose and must not grow a hardcoded newest version; this
// test reads the applied version and walks down to that same fixed point.
func TestWS2MigrationsUpDown(t *testing.T) {
	ctx := context.Background()
	cfg := cfgFor(t, scratchDSN(t))
	if err := Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var dbname string
	if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&dbname); err != nil {
		t.Fatal(err)
	}
	if dbname != scratchName() || !strings.HasPrefix(dbname, scratchPrefix) {
		t.Fatalf("migration tests must run against the scratch database, got %q", dbname)
	}

	body, err := fs.ReadFile(migrationsFS, "migrations/0032_rls_fail_closed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(body)), "password") {
		t.Fatal("0032 must not bake a password into SQL")
	}

	assertWS2Up(t, ctx, pool)

	for {
		v := appliedVersion(t, ctx, pool)
		if v <= 31 {
			break
		}
		if err := Migrate(ctx, cfg, "down"); err != nil {
			t.Fatalf("migrate down from %d: %v", v, err)
		}
		switch v {
		case 35:
			var def string
			if err := pool.QueryRow(ctx, `
				SELECT pg_get_triggerdef(oid) FROM pg_trigger
				WHERE tgname = 'tickets_search_trigger' AND NOT tgisinternal`).Scan(&def); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(def, "UPDATE OF") {
				t.Fatalf("down 0035 left a column-specific search trigger: %s", def)
			}
		case 34:
			var n int
			if err := pool.QueryRow(ctx, `
				SELECT count(*) FROM pg_indexes
				WHERE indexname IN (
					'tickets_opened_by_idx','tickets_resolved_by_idx','tickets_closed_by_idx',
					'ticket_comments_author_idx','ticket_activities_actor_idx',
					'notification_deliveries_user_idx')`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("down 0034 left %d fk indexes", n)
			}
		case 33:
			var n int
			if err := pool.QueryRow(ctx, `
				SELECT count(*) FROM pg_indexes
				WHERE indexname IN (
					'outbox_events_pending_created_idx','outbox_events_processed_idx','outbox_events_dead_idx')`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("down 0033 left %d outbox indexes", n)
			}
		case 32:
			var groups int
			if err := pool.QueryRow(ctx, `
				SELECT count(*) FROM pg_policies
				WHERE tablename IN ('groups','group_members') AND policyname = 'tenant_isolation'`).Scan(&groups); err != nil {
				t.Fatal(err)
			}
			if groups != 0 {
				t.Errorf("down 0032 left %d policies on groups", groups)
			}
			var closed int
			if err := pool.QueryRow(ctx, `
				SELECT count(*) FROM pg_policy p
				JOIN pg_class c ON c.oid = p.polrelid
				WHERE p.polname = 'tenant_isolation'
				  AND pg_get_expr(p.polqual, c.oid) ILIKE '%THEN false%'`).Scan(&closed); err != nil {
				t.Fatal(err)
			}
			if closed != 0 {
				t.Errorf("down 0032 left %d fail-closed policies; 0014 is fail-open", closed)
			}
		}
	}

	if err := Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate up after down: %v", err)
	}
	assertWS2Up(t, ctx, pool)
}

func appliedVersion(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func assertWS2Up(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var closed, open int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE pg_get_expr(p.polqual, c.oid) ILIKE '%THEN false%'),
			count(*) FILTER (WHERE pg_get_expr(p.polqual, c.oid) ILIKE '%THEN true%')
		FROM pg_policy p
		JOIN pg_class c ON c.oid = p.polrelid
		WHERE p.polname = 'tenant_isolation'`).Scan(&closed, &open); err != nil {
		t.Fatal(err)
	}
	if open != 0 || closed == 0 {
		t.Fatalf("tenant_isolation after up: closed=%d open=%d", closed, open)
	}
	var groupsForced bool
	if err := pool.QueryRow(ctx, `
		SELECT bool_and(c.relrowsecurity AND c.relforcerowsecurity)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname IN ('groups','group_members')`).Scan(&groupsForced); err != nil {
		t.Fatal(err)
	}
	if !groupsForced {
		t.Fatal("groups and group_members must FORCE row level security")
	}
	var appLogin, workerBypass bool
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT rolcanlogin FROM pg_roles WHERE rolname = 'quikticket_app'),
			(SELECT rolbypassrls FROM pg_roles WHERE rolname = 'quikticket_worker')`).Scan(&appLogin, &workerBypass); err != nil {
		t.Fatal(err)
	}
	if appLogin || !workerBypass {
		t.Fatalf("roles: app login=%v worker bypass=%v", appLogin, workerBypass)
	}
	var member bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_auth_members m
			JOIN pg_roles w ON w.oid = m.roleid AND w.rolname = 'quikticket_worker'
			JOIN pg_roles a ON a.oid = m.member AND a.rolname = 'quikticket_app'
		)`).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if member {
		t.Fatal("quikticket_worker is granted to quikticket_app")
	}
	var indexes int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes WHERE indexname IN (
			'outbox_events_pending_created_idx','outbox_events_processed_idx','outbox_events_dead_idx',
			'tickets_opened_by_idx','tickets_resolved_by_idx','tickets_closed_by_idx',
			'ticket_comments_author_idx','ticket_activities_actor_idx',
			'notification_deliveries_user_idx')`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 9 {
		t.Fatalf("ws2 indexes = %d, want 9", indexes)
	}
	var def string
	if err := pool.QueryRow(ctx, `
		SELECT pg_get_triggerdef(oid) FROM pg_trigger
		WHERE tgname = 'tickets_search_trigger' AND NOT tgisinternal`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "UPDATE OF") {
		t.Fatalf("search trigger = %s, want UPDATE OF the searchable columns", def)
	}
	var helper int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc WHERE proname = 'quikticket_rls_apply'`).Scan(&helper); err != nil {
		t.Fatal(err)
	}
	if helper != 0 {
		t.Fatal("quikticket_rls_apply must not survive the migration")
	}
}
