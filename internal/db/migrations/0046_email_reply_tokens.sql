-- +goose Up
-- Reply tokens authorize inbound mail. The From header is not a credential:
-- a token minted onto Reply-To (plus-address) names the user and ticket.
-- Unknown senders are quarantined instead of becoming accounts.
--
-- hnsw.iterative_scan is a pgvector session GUC (0.8+). When the server
-- knows the setting, new connections on this database keep scanning filtered
-- ANN queries until LIMIT is filled (relaxed_order). Older pgvector builds
-- and roles that cannot ALTER DATABASE leave the GUC unset.

ALTER TABLE email_ingestions DROP CONSTRAINT IF EXISTS email_ingestions_status_check;
ALTER TABLE email_ingestions ADD CONSTRAINT email_ingestions_status_check
    CHECK (status IN ('claimed', 'created', 'failed', 'quarantined'));

CREATE TABLE ticket_reply_tokens (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token      text NOT NULL CHECK (token ~ '^[a-f0-9]{32}$'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, token),
    UNIQUE (tenant_id, ticket_id, user_id)
);
CREATE INDEX ticket_reply_tokens_ticket_idx ON ticket_reply_tokens (tenant_id, ticket_id);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['ticket_reply_tokens']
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

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_settings WHERE name = 'hnsw.iterative_scan') THEN
        EXECUTE format(
            'ALTER DATABASE %I SET hnsw.iterative_scan = %L',
            current_database(), 'relaxed_order');
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'hnsw.iterative_scan left at the server default: %', SQLERRM;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_settings WHERE name = 'hnsw.iterative_scan') THEN
        EXECUTE format('ALTER DATABASE %I RESET hnsw.iterative_scan', current_database());
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'hnsw.iterative_scan not reset: %', SQLERRM;
END
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS ticket_reply_tokens;

ALTER TABLE email_ingestions DROP CONSTRAINT IF EXISTS email_ingestions_status_check;
ALTER TABLE email_ingestions ADD CONSTRAINT email_ingestions_status_check
    CHECK (status IN ('claimed', 'created', 'failed'));
