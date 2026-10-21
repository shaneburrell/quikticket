-- +goose Up
-- 0030: Automation rules (event-driven + scheduled), loop-prevention run ledger,
-- rule execution traces, and queue group-restricted visibility.

ALTER TABLE queues
    ADD COLUMN IF NOT EXISTS restricted boolean NOT NULL DEFAULT false;

CREATE TABLE automation_rules (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name          citext NOT NULL,
    description   text NOT NULL DEFAULT '',
    trigger       text NOT NULL DEFAULT 'ticket_updated' CHECK (trigger IN ('ticket_updated', 'comment_added', 'status_changed', 'schedule_hourly', 'on_update', 'scheduled')),
    sort          integer NOT NULL DEFAULT 100,
    is_active     boolean NOT NULL DEFAULT true,
    stop_on_match boolean NOT NULL DEFAULT false,
    conditions    jsonb NOT NULL DEFAULT '[]'::jsonb,
    actions       jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX automation_rules_tenant_idx ON automation_rules (tenant_id, trigger, sort);

-- Loop-prevention ledger: a scheduled or event-driven rule records its fire per
-- ticket version so the same rule cannot re-fire in an infinite cycle.
CREATE TABLE automation_runs (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    rule_id        uuid NOT NULL REFERENCES automation_rules(id) ON DELETE CASCADE,
    ticket_id      uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    ticket_version integer NOT NULL DEFAULT 1,
    fired_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (rule_id, ticket_id, ticket_version)
);
CREATE INDEX automation_runs_ticket_idx ON automation_runs (tenant_id, ticket_id, fired_at);

-- Explainability trace: records why routing/SLA/automation rules matched or skipped.
CREATE TABLE rule_executions (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    phase      text NOT NULL CHECK (phase IN ('on_create', 'on_update', 'scheduled', 'routing', 'sla', 'automation')),
    rule_id    uuid,
    rule_name  text NOT NULL,
    matched    boolean NOT NULL DEFAULT false,
    reason     text NOT NULL DEFAULT '',
    applied    jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX rule_executions_ticket_idx ON rule_executions (tenant_id, ticket_id, created_at);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['automation_rules', 'automation_runs', 'rule_executions']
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
$$;
-- +goose StatementEnd

SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS rule_executions;
DROP TABLE IF EXISTS automation_runs;
DROP TABLE IF EXISTS automation_rules;
ALTER TABLE queues DROP COLUMN IF EXISTS restricted;
