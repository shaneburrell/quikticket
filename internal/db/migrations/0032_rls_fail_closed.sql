-- +goose NO TRANSACTION
-- +goose Up
-- Fail closed when app.tenant_id is unset or empty. 0014 let those sessions
-- see every row; that was a backstop hole, not the policy we want.
--
-- quikticket_app stays NOLOGIN. A credential and LOGIN are deploy config
-- (the Helm chart already creates the role NOLOGIN). This file must not
-- contain either. quikticket_worker is the cross-tenant job role. It is
-- not granted to quikticket_app, so the request path cannot assume it.
--
-- FORCE RLS applies to the table owner. Migrations and the owner role keep
-- working through tenant_owner_bypass (PERMISSIVE, owner only). Everyone
-- else, including quikticket_app, is denied when the GUC is missing.
-- The predicate is CASE: Postgres does not short-circuit AND/OR, and the
-- empty-GUC arm must not cast '' to uuid.
--
-- Roles are cluster-global and may already exist, and CREATE/ALTER ROLE
-- cannot run inside a transaction, so this migration is idempotent and
-- marked NO TRANSACTION.

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
        BEGIN
            CREATE ROLE quikticket_app NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB;
        EXCEPTION WHEN insufficient_privilege THEN
            RAISE WARNING 'quikticket_app was not created: %', SQLERRM;
        END;
    ELSE
        BEGIN
            ALTER ROLE quikticket_app WITH NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB;
        EXCEPTION WHEN insufficient_privilege THEN
            BEGIN
                ALTER ROLE quikticket_app WITH NOLOGIN;
            EXCEPTION WHEN insufficient_privilege THEN
                RAISE WARNING 'quikticket_app login flag left unchanged: %', SQLERRM;
            END;
        END;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker') THEN
        BEGIN
            CREATE ROLE quikticket_worker NOLOGIN BYPASSRLS NOSUPERUSER NOCREATEROLE NOCREATEDB;
        EXCEPTION WHEN insufficient_privilege THEN
            BEGIN
                -- BYPASSRLS is superuser-only. The permissive worker policy
                -- below is the exception when the attribute cannot be set.
                CREATE ROLE quikticket_worker NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB;
            EXCEPTION WHEN insufficient_privilege THEN
                RAISE WARNING 'quikticket_worker was not created: %', SQLERRM;
            END;
        END;
    ELSE
        BEGIN
            ALTER ROLE quikticket_worker WITH NOLOGIN BYPASSRLS NOSUPERUSER NOCREATEROLE NOCREATEDB;
        EXCEPTION WHEN insufficient_privilege THEN
            BEGIN
                ALTER ROLE quikticket_worker WITH NOLOGIN;
            EXCEPTION WHEN insufficient_privilege THEN
                RAISE WARNING 'quikticket_worker left unchanged: %', SQLERRM;
            END;
        END;
    END IF;

    -- Never let the request role become the worker.
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app')
       AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker') THEN
        REVOKE quikticket_worker FROM quikticket_app;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION quikticket_rls_apply(tbl text, fail_closed boolean)
RETURNS void
LANGUAGE plpgsql
AS $fn$
DECLARE
    pred text;
    owner name;
    has_worker boolean;
BEGIN
    IF fail_closed THEN
        pred := $pred$CASE WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN FALSE ELSE tenant_id = current_setting('app.tenant_id', true)::uuid END$pred$;
    ELSE
        pred := $pred$CASE WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN TRUE ELSE tenant_id = current_setting('app.tenant_id', true)::uuid END$pred$;
    END IF;

    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', tbl);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', tbl);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', tbl);
    EXECUTE format(
        'CREATE POLICY tenant_isolation ON %I AS PERMISSIVE FOR ALL TO PUBLIC USING (%s) WITH CHECK (%s)',
        tbl, pred, pred);

    EXECUTE format('DROP POLICY IF EXISTS tenant_owner_bypass ON %I', tbl);
    EXECUTE format('DROP POLICY IF EXISTS tenant_worker_bypass ON %I', tbl);

    IF NOT fail_closed THEN
        RETURN;
    END IF;

    SELECT pg_get_userbyid(c.relowner) INTO owner
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public' AND c.relname = tbl;
    IF owner IS NOT NULL THEN
        EXECUTE format(
            'CREATE POLICY tenant_owner_bypass ON %I AS PERMISSIVE FOR ALL TO %I USING (true) WITH CHECK (true)',
            tbl, owner);
    END IF;

    SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker') INTO has_worker;
    IF has_worker THEN
        EXECUTE format(
            'CREATE POLICY tenant_worker_bypass ON %I AS PERMISSIVE FOR ALL TO quikticket_worker USING (true) WITH CHECK (true)',
            tbl);
    END IF;

    -- groups and group_members were excluded from 0011, so they never
    -- received the runtime grants the other tenant tables have.
    IF tbl IN ('groups', 'group_members') THEN
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', tbl);
    END IF;
END
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION quikticket_rls_apply(text, boolean) FROM PUBLIC;

-- +goose StatementBegin
DO $$
DECLARE
    rec record;
    t text;
    has_worker boolean;
BEGIN
    FOR rec IN
        SELECT DISTINCT tablename
        FROM pg_policies
        WHERE policyname = 'tenant_isolation'
        ORDER BY tablename
    LOOP
        PERFORM quikticket_rls_apply(rec.tablename, true);
    END LOOP;

    FOREACH t IN ARRAY ARRAY['groups', 'group_members']
    LOOP
        PERFORM quikticket_rls_apply(t, true);
    END LOOP;

    SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker') INTO has_worker;
    IF has_worker THEN
        GRANT USAGE ON SCHEMA public TO quikticket_worker;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO quikticket_worker;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public
            GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO quikticket_worker;
    END IF;
END
$$;
-- +goose StatementEnd

DROP FUNCTION IF EXISTS quikticket_rls_apply(text, boolean);

-- +goose Down

-- +goose StatementBegin
DO $$
DECLARE
    rec record;
    t text;
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_worker') THEN
        REVOKE ALL ON ALL TABLES IN SCHEMA public FROM quikticket_worker;
        REVOKE ALL ON SCHEMA public FROM quikticket_worker;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public
            REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM quikticket_worker;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
            REVOKE quikticket_worker FROM quikticket_app;
        END IF;
    END IF;

    FOR rec IN
        SELECT DISTINCT tablename
        FROM pg_policies
        WHERE policyname IN ('tenant_owner_bypass', 'tenant_worker_bypass')
        ORDER BY tablename
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_owner_bypass ON %I', rec.tablename);
        EXECUTE format('DROP POLICY IF EXISTS tenant_worker_bypass ON %I', rec.tablename);
    END LOOP;

    -- 0011 left these two unprotected on purpose. Put that back.
    FOREACH t IN ARRAY ARRAY['groups', 'group_members']
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_owner_bypass ON %I', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_worker_bypass ON %I', t);
        EXECUTE format('ALTER TABLE %I NO FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I DISABLE ROW LEVEL SECURITY', t);
        EXECUTE format('REVOKE ALL ON %I FROM quikticket_app', t);
    END LOOP;

    FOR rec IN
        SELECT DISTINCT tablename
        FROM pg_policies
        WHERE policyname = 'tenant_isolation'
        ORDER BY tablename
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', rec.tablename);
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
        $fmt$, rec.tablename);
    END LOOP;
END
$$;
-- +goose StatementEnd

DROP FUNCTION IF EXISTS quikticket_rls_apply(text, boolean);
