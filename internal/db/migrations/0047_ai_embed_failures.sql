-- +goose Up
-- A failed embed is remembered so the next tick skips that entity instead of
-- stalling the tenant. The queue compares tickets.updated_at with the stored
-- vector (and this row); it does not re-hash every open ticket.

CREATE TABLE ai_embed_failures (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    entity_type text NOT NULL CHECK (entity_type IN ('ticket', 'kb_article')),
    entity_id   uuid NOT NULL,
    model       text NOT NULL,
    last_error  text NOT NULL DEFAULT '',
    attempts    integer NOT NULL DEFAULT 1,
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, entity_type, entity_id, model)
);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['ai_embed_failures']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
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
        $fmt$, t);
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', t);
        END IF;
    END LOOP;
END
$$;
-- +goose StatementEnd

SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS ai_embed_failures;
