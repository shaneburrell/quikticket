-- +goose Up
-- 0018: inbound e-mail ledger (Day 14).
--
-- One row per Message-ID seen for a tenant — the idempotency key that makes
-- the IMAP poller safe to re-run after any crash, and the audit trail of what
-- arrived and which ticket it became. A poison message lands here with
-- status='failed' rather than blocking the mailbox forever.

CREATE TABLE email_ingestions (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    message_id text NOT NULL,
    sender     text NOT NULL DEFAULT '',
    subject    text NOT NULL DEFAULT '',
    mailbox    text NOT NULL DEFAULT '',
    uid        bigint NOT NULL DEFAULT 0,
    status     text NOT NULL DEFAULT 'claimed'
               CHECK (status IN ('claimed', 'created', 'failed')),
    ticket_id  uuid REFERENCES tickets(id) ON DELETE SET NULL,
    error      text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, message_id)
);

CREATE INDEX email_ingestions_ticket_idx ON email_ingestions (tenant_id, ticket_id)
    WHERE ticket_id IS NOT NULL;

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['email_ingestions']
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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', t);
    END LOOP;
END
$$
-- +goose StatementEnd

-- +goose Down
DROP TABLE IF EXISTS email_ingestions;
