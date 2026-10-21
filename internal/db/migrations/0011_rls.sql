-- +goose Up

-- Day 11: Postgres row-level security. The app keeps its explicit
-- WHERE tenant_id = $1 filters as the first line of defense; RLS is the
-- second. The catch: a superuser (the compose/dev role) bypasses even FORCE
-- ROW LEVEL SECURITY, so the guarantee is only real for a non-privileged
-- runtime role. This migration creates quikticket_app (NOBYPASSRLS) and
-- gives every tenant table a tenant_isolation policy keyed on the
-- app.tenant_id GUC that db.RunInTenantTx already sets on every write tx.
--
-- While the runtime still connects as the owner, the policies are inert for
-- the app and live for quikticket_app: the integration test (rls_test.go)
-- SET LOCAL ROLEs into it to prove a forgotten filter returns zero rows
-- instead of another tenant's data. docs/RUNBOOK.md documents what a real
-- cutover of the DSN requires (per-request tenant context on reads too).
--
-- Excluded from the policy on purpose (bootstrap and plumbing — justified
-- per table):
--   * identity bootstrap: sessions, api_tokens, auth_attempts, invites,
--     memberships, roles, groups, group_members. Their lookups resolve the
--     *tenant itself* (token hash / email+slug) before any tenant context
--     exists; they are guarded by unguessable hashes and filter by tenant
--     whenever one is known.
--   * global queues: outbox_events (drained cross-tenant by the worker),
--     webhook_deliveries / notification_deliveries (retry scanners),
--     mcp_tool_calls (written straight off the pool as call telemetry),
--     idempotency_keys (middleware plumbing keyed by caller token).

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
        CREATE ROLE quikticket_app LOGIN PASSWORD 'quikticket-app-dev'
            NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB;
    END IF;
END
$$;
-- +goose StatementEnd

GRANT USAGE ON SCHEMA public TO quikticket_app;

-- +goose StatementBegin
DO $$
DECLARE
    t record;
    excluded text[] := ARRAY[
        'sessions', 'api_tokens', 'auth_attempts', 'invites', 'memberships',
        'roles', 'groups', 'group_members',
        'outbox_events', 'webhook_deliveries', 'notification_deliveries',
        'mcp_tool_calls', 'idempotency_keys'
    ];
BEGIN
    FOR t IN
        SELECT c.table_name
        FROM information_schema.columns c
        WHERE c.table_schema = 'public'
          AND c.column_name = 'tenant_id'
        ORDER BY c.table_name
    LOOP
        IF t.table_name = ANY (excluded) THEN
            CONTINUE;
        END IF;
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t.table_name);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t.table_name);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t.table_name);
        -- current_setting(.., true) is NULL when unset, so an unscoped session
        -- compares against NULL and sees zero rows. Fail closed, always.
        EXECUTE format($fmt$
            CREATE POLICY tenant_isolation ON %I
                AS PERMISSIVE FOR ALL TO PUBLIC
                USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
                WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid)
        $fmt$, t.table_name);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', t.table_name);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
DO $$
DECLARE
    t record;
BEGIN
    FOR t IN SELECT tablename FROM pg_policies WHERE policyname = 'tenant_isolation' ORDER BY tablename
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t.tablename);
        EXECUTE format('ALTER TABLE %I NO FORCE ROW LEVEL SECURITY', t.tablename);
        EXECUTE format('ALTER TABLE %I DISABLE ROW LEVEL SECURITY', t.tablename);
    END LOOP;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON SCHEMA public FROM quikticket_app;
-- The role itself survives (roles are cluster-wide; other databases may use it).
