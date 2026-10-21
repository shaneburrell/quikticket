-- +goose Up
-- 0014: rethink the RLS predicate to match how the application actually queries.
--
-- 0011 created a strict policy: tenant_id must equal the app.tenant_id GUC,
-- which fails CLOSED when no GUC is set. That assumed every statement runs
-- inside db.RunInTenantTx. It does not — by design:
--
--   * most read endpoints filter by tenant via a bound $1 parameter and run
--     on a pool connection with no GUC (reads are already tenant-filtered;
--     wrapping them in a tx buys nothing);
--   * cross-tenant worker sweeps (SLA claim, outbox claim, TTL, escalation
--     tenant-listing) deliberately see every tenant;
--   * MCP tools and REST handlers share those paths.
--
-- Under Compose this was invisible: the compose DB role is a real superuser,
-- so FORCE'd policies were never evaluated. Running against a non-superuser
-- owner (CloudNativePG) made every unscoped read return zero rows and the
-- sweep passes dead — i.e. the strict policy silently broke the product
-- instead of protecting it.
--
-- New semantics: the policy is an ENFORCEMENT BACKSTOP for bound statements,
-- not the front line.
--   * GUC set to a real tenant → strict equality (a mismatched tenant can
--     never leak across, even through a parameter bug);
--   * GUC unset or empty (parameter-filtered reads, cross-tenant sweeps) →
--     every row passes, and isolation is the application's parameter
--     discipline (repo tests + authz cover those paths).
-- RunInTenantTx is still the doctrine for writes, and it is what makes the
-- backstop bite. Hardening roadmap: wrap every read in a tenant tx, then
-- flip the predicate back to strict.
--
-- The predicate is a CASE, not `NULLIF(...) IS NULL OR tenant_id = ...` —
-- Postgres does NOT guarantee short-circuit evaluation for boolean OR, so
-- the `''::uuid` cast still gets evaluated and raises 22P02 for an empty
-- GUC. CASE evaluates its arguments in order and stops at the first truth,
-- which is the documented guarantee this predicate needs. It stays inline
-- (no helper function) so the drift test in internal/db/rls_test.go can see
-- it in pg_policies.

-- +goose StatementBegin
DO $$
DECLARE
    t record;
BEGIN
    FOR t IN SELECT tablename FROM pg_policies WHERE policyname = 'tenant_isolation' ORDER BY tablename
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t.tablename);
        EXECUTE format($fmt$
            CREATE POLICY tenant_isolation ON %I
                AS PERMISSIVE FOR ALL TO PUBLIC
                USING (
                    CASE
                        WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN TRUE
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
                WITH CHECK (
                    CASE
                        WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN TRUE
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
        $fmt$, t.tablename);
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
        EXECUTE format($fmt$
            CREATE POLICY tenant_isolation ON %I
                AS PERMISSIVE FOR ALL TO PUBLIC
                USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
                WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid)
        $fmt$, t.tablename);
    END LOOP;
END
$$;
-- +goose StatementEnd
