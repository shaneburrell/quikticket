-- +goose Up
-- 0025: user-owned and optionally shared ticket-list views.

CREATE TABLE saved_views (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    owner_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         text NOT NULL,
    domain       text NOT NULL DEFAULT 'tickets',
    query_params jsonb NOT NULL DEFAULT '{}'::jsonb,
    columns      text[] NOT NULL DEFAULT '{}',
    view_mode    text NOT NULL DEFAULT 'list',
    is_shared    boolean NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX saved_views_tenant_domain_owner_idx
    ON saved_views (tenant_id, domain, owner_id);
CREATE UNIQUE INDEX saved_views_tenant_domain_owner_name_idx
    ON saved_views (tenant_id, domain, owner_id, name);

ALTER TABLE saved_views ENABLE ROW LEVEL SECURITY;
ALTER TABLE saved_views FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON saved_views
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
    );

GRANT SELECT, INSERT, UPDATE, DELETE ON saved_views TO quikticket_app;

-- +goose Down
DROP TABLE saved_views;
