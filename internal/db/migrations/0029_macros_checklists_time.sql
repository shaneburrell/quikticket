-- +goose Up
-- 0029: Agent productivity ergonomics — canned responses/macros, ticket checklists,
-- and time tracking / work logs.

CREATE TABLE macros (
    id                 uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id          uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    owner_id           uuid REFERENCES users(id) ON DELETE CASCADE,
    name               citext NOT NULL,
    visibility         text NOT NULL DEFAULT 'shared' CHECK (visibility IN ('personal', 'shared')),
    body_template      text NOT NULL DEFAULT '',
    comment_visibility text NOT NULL DEFAULT 'public' CHECK (comment_visibility IN ('public', 'internal')),
    actions            jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX macros_tenant_idx ON macros (tenant_id, visibility);

CREATE TABLE ticket_checklist_items (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    position   integer NOT NULL DEFAULT 100,
    title      text NOT NULL,
    required   boolean NOT NULL DEFAULT false,
    done_at    timestamptz,
    done_by    uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ticket_checklist_items_ticket_idx ON ticket_checklist_items (tenant_id, ticket_id, position);

CREATE TABLE ticket_time_entries (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    minutes    integer NOT NULL CHECK (minutes > 0 AND minutes <= 1440),
    billable   boolean NOT NULL DEFAULT false,
    work_date  date NOT NULL DEFAULT CURRENT_DATE,
    note       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ticket_time_entries_ticket_idx ON ticket_time_entries (tenant_id, ticket_id, created_at);
CREATE INDEX ticket_time_entries_user_idx ON ticket_time_entries (tenant_id, user_id, created_at);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['macros', 'ticket_checklist_items', 'ticket_time_entries']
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
DROP TABLE IF EXISTS ticket_time_entries;
DROP TABLE IF EXISTS ticket_checklist_items;
DROP TABLE IF EXISTS macros;
