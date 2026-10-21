-- +goose Up
-- 0031: Monitoring alert deduplication, business service health banner,
-- major-incident "I'm affected too" subscribers, global change freeze windows,
-- and ITAM asset custody + license allocation ledgers.

ALTER TABLE business_services
    ADD COLUMN IF NOT EXISTS health_status text NOT NULL DEFAULT 'operational'
        CHECK (health_status IN ('operational', 'degraded', 'major_outage', 'maintenance')),
    ADD COLUMN IF NOT EXISTS status_note text NOT NULL DEFAULT '';

CREATE TABLE monitoring_alerts (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    fingerprint   text NOT NULL,
    source        text NOT NULL DEFAULT 'webhook',
    status        text NOT NULL DEFAULT 'firing' CHECK (status IN ('firing', 'acknowledged', 'resolved')),
    severity      text NOT NULL DEFAULT 'high' CHECK (severity IN ('critical', 'high', 'medium', 'low')),
    title         text NOT NULL,
    description   text NOT NULL DEFAULT '',
    ci_id         uuid REFERENCES configuration_items(id) ON DELETE SET NULL,
    ticket_id     uuid REFERENCES tickets(id) ON DELETE SET NULL,
    occurrences   integer NOT NULL DEFAULT 1,
    payload       jsonb NOT NULL DEFAULT '{}'::jsonb,
    first_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    resolved_at   timestamptz,
    UNIQUE (tenant_id, fingerprint)
);
CREATE INDEX monitoring_alerts_tenant_status_idx ON monitoring_alerts (tenant_id, status, last_seen_at DESC);

CREATE TABLE incident_subscribers (
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (ticket_id, user_id)
);
CREATE INDEX incident_subscribers_tenant_idx ON incident_subscribers (tenant_id, ticket_id);

CREATE TABLE change_freeze_windows (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id        uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name             citext NOT NULL,
    reason           text NOT NULL DEFAULT '',
    starts_at        timestamptz NOT NULL,
    ends_at          timestamptz NOT NULL,
    scope_service_id uuid REFERENCES business_services(id) ON DELETE SET NULL,
    enforcement      text NOT NULL DEFAULT 'block' CHECK (enforcement IN ('warn', 'block')),
    created_by       uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    CHECK (ends_at > starts_at)
);
CREATE INDEX change_freeze_windows_tenant_idx ON change_freeze_windows (tenant_id, starts_at, ends_at);

CREATE TABLE asset_custody_log (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    asset_id   uuid NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    action     text NOT NULL CHECK (action IN ('checkout', 'checkin', 'repair', 'retire')),
    user_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    actor_id   uuid REFERENCES users(id) ON DELETE SET NULL,
    condition  text NOT NULL DEFAULT '',
    note       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX asset_custody_log_asset_idx ON asset_custody_log (tenant_id, asset_id, created_at DESC);

CREATE TABLE license_allocations (
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    license_id   uuid NOT NULL REFERENCES licenses(id) ON DELETE CASCADE,
    user_id      uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    asset_id     uuid REFERENCES assets(id) ON DELETE SET NULL,
    allocated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (license_id, user_id)
);
CREATE INDEX license_allocations_tenant_idx ON license_allocations (tenant_id, license_id);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'monitoring_alerts',
        'incident_subscribers',
        'change_freeze_windows',
        'asset_custody_log',
        'license_allocations'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
        EXECUTE format($p$
            CREATE POLICY tenant_isolation ON %I
                USING (
                    CASE
                        WHEN nullif(current_setting('app.tenant_id', true), '') IS NULL THEN true
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
                WITH CHECK (
                    CASE
                        WHEN nullif(current_setting('app.tenant_id', true), '') IS NULL THEN false
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
        $p$, t);
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', t);
        END IF;
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE IF EXISTS license_allocations;
DROP TABLE IF EXISTS asset_custody_log;
DROP TABLE IF EXISTS change_freeze_windows;
DROP TABLE IF EXISTS incident_subscribers;
DROP TABLE IF EXISTS monitoring_alerts;
ALTER TABLE business_services
    DROP COLUMN IF EXISTS status_note,
    DROP COLUMN IF EXISTS health_status;
