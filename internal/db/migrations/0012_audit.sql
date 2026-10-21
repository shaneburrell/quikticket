-- +goose Up

-- Day 11: immutable, tamper-evident audit trail. Every governance-relevant
-- action appends a row whose row_hash covers the row payload plus the
-- previous row's hash (per-tenant chain). Rewriting history means either
-- breaking a hash or noticing the break: the verify endpoint recomputes the
-- whole chain. Retention is honest about it: a purge records the last
-- purged row's hash as the chain's new anchor instead of silently truncating.
--
-- The service layer computes hashes (Go is the only writer); Postgres keeps
-- opportunists out via trigger: rows cannot be updated, and deletes are only
-- honored when app.audit_purge is set — which only the retention job does,
-- inside its own transaction.

CREATE TABLE audit_log (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    actor_id    uuid,                                -- NULL for pre-identity events
    actor_name  text NOT NULL DEFAULT '',
    action      text NOT NULL,                       -- e.g. ticket.transition
    entity      text NOT NULL,                       -- e.g. ticket
    entity_id   text NOT NULL DEFAULT '',
    summary     text NOT NULL DEFAULT '',
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    occurred_at timestamptz NOT NULL,               -- service clock, never defaults
    prev_hash   bytea,                              -- 32B; NULL only on a chain anchor
    row_hash    bytea NOT NULL CHECK (octet_length(row_hash) = 32),
    seq         bigint NOT NULL                     -- 1-based position in the tenant chain
);

CREATE INDEX audit_log_tenant_time_idx ON audit_log (tenant_id, occurred_at);
CREATE INDEX audit_log_entity_idx     ON audit_log (tenant_id, entity, entity_id);
CREATE INDEX audit_log_actor_idx      ON audit_log (tenant_id, actor_id, occurred_at);
CREATE UNIQUE INDEX audit_log_seq_key ON audit_log (tenant_id, seq);

-- Chain head per tenant. Row-locked during insert, which is what serializes
-- appends without table-wide contention.
CREATE TABLE audit_chain (
    tenant_id   uuid PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_hash   bytea NOT NULL,
    seq         bigint NOT NULL DEFAULT 0,
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- Retention bookkeeping: each purge records the hash of the newest row it
-- deleted, so the verifier knows the survivors' predecessor is intentionally
-- gone (and that nothing was deleted that should have survived).
CREATE TABLE audit_purges (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    purged_before  timestamptz NOT NULL,
    purged_rows    bigint NOT NULL,
    last_deleted_hash bytea NOT NULL,               -- new chain anchor
    purged_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX audit_purges_tenant_idx ON audit_purges (tenant_id, purged_before);

-- +goose StatementBegin
CREATE FUNCTION audit_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'audit_log is append-only: UPDATE is forbidden'
            USING ERRCODE = '42809';
    END IF;
    -- TG_OP = 'DELETE'. Two sanctioned paths:
    --   1. the retention job, inside its own tx with app.audit_purge set;
    --   2. ON DELETE CASCADE from tenants (tenant teardown / GDPR erasure) —
    --      during a cascade the parent tenant row is already gone when this
    --      trigger fires, so absence of the tenant means "the whole tenant
    --      is being removed", which is legitimate.
    IF current_setting('app.audit_purge', true) IS DISTINCT FROM 'on'
       AND EXISTS (SELECT 1 FROM tenants tn WHERE tn.id = OLD.tenant_id) THEN
        RAISE EXCEPTION 'audit_log rows may only be removed by the retention job'
            USING ERRCODE = '42501';
    END IF;
    RETURN OLD;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER audit_immutable
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_immutable();

-- Migration 0011 could only wrap tables that existed when it ran; these three
-- join the same tenant_isolation regime here so the coverage test in
-- internal/db/rls_test.go keeps its "every tenant table is guarded" promise.
-- Appends already run inside the acting tenant's transaction (GUC set); the
-- retention job runs per tenant via RunInTenantTx.
ALTER TABLE audit_log   ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_log   FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_chain ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_chain FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_purges ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_purges FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON audit_log
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE POLICY tenant_isolation ON audit_chain
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
CREATE POLICY tenant_isolation ON audit_purges
    AS PERMISSIVE FOR ALL TO PUBLIC
    USING (tenant_id = current_setting('app.tenant_id', true)::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

GRANT SELECT, INSERT, UPDATE, DELETE ON audit_log TO quikticket_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON audit_chain TO quikticket_app;
GRANT SELECT, INSERT ON audit_purges TO quikticket_app;

-- +goose Down
DROP TRIGGER audit_immutable ON audit_log;
DROP FUNCTION audit_immutable();
DROP TABLE audit_purges;
DROP TABLE audit_chain;
DROP TABLE audit_log;
