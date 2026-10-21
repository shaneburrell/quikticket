-- Day 6: CMDB — configuration items with typed attributes, relationships with
-- cycle protection, business services, maintenance windows, and the asset
-- ledger (assets / licenses / contracts).
--
-- Direction convention for ci_relationships: "source <relation> target" reads
-- forward, e.g. `web-01 runs_on db-host01`. Blast radius walks edges BACKWARDS:
-- when the target dies, every source that runs/hosted/depends on it is impacted.
-- +goose Up

-- CI classes are fixed (the impact engine treats them structurally), but the
-- tenant-visible taxonomy is data: "Windows Server", "Postgres", "Load balancer".
CREATE TABLE ci_types (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    class       text NOT NULL CHECK (class IN
                ('application', 'service', 'hardware', 'software', 'network', 'cloud', 'database', 'other')),
    description text NOT NULL DEFAULT '',
    -- light field contract for discovery + UI forms: {"ip":{"label":"IP","type":"string"},…}
    attributes  jsonb NOT NULL DEFAULT '{}'::jsonb,
    is_active   boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX ci_types_tenant_idx ON ci_types (tenant_id);

-- The registry itself. sys_id is the natural key discovery agents reconcile by;
-- name is the human key. attributes is free-form jsonb validated (loosely)
-- against the ci_type's attribute contract.
CREATE TABLE configuration_items (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ci_type_id     uuid NOT NULL REFERENCES ci_types(id) ON DELETE RESTRICT,
    sys_id         citext,
    name           citext NOT NULL,
    description    text NOT NULL DEFAULT '',
    status         text NOT NULL DEFAULT 'operational'
                   CHECK (status IN ('operational', 'in_maintenance', 'in_testing', 'defective', 'retired')),
    use_status     text NOT NULL DEFAULT 'live'
                   CHECK (use_status IN ('live', 'pre-production', 'retired')),
    criticality    text NOT NULL DEFAULT 'unknown'
                   CHECK (criticality IN ('critical', 'high', 'medium', 'low', 'unknown')),
    attributes     jsonb NOT NULL DEFAULT '{}'::jsonb,
    location       text NOT NULL DEFAULT '',
    owner_id       uuid REFERENCES users(id) ON DELETE SET NULL,
    support_group  citext,
    -- discovery bookkeeping: which system last wrote this row and when it was
    -- last seen; the reconciliation report flags stale rows.
    source         text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'discovery', 'import')),
    last_seen_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    UNIQUE (tenant_id, sys_id)
);
CREATE INDEX configuration_items_tenant_idx ON configuration_items (tenant_id, status);
CREATE INDEX configuration_items_type_idx ON configuration_items (ci_type_id);

-- Relationships. Cycles (A depends_on B depends_on A) are rejected in the
-- service layer with a recursive walk before insert — Postgres has no native
-- cycle constraint on directed edges.
CREATE TABLE ci_relationships (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    source_id   uuid NOT NULL REFERENCES configuration_items(id) ON DELETE CASCADE,
    target_id   uuid NOT NULL REFERENCES configuration_items(id) ON DELETE CASCADE,
    relation    text NOT NULL CHECK (relation IN
                ('depends_on', 'runs_on', 'hosted_by', 'load_balanced_by', 'connects_to')),
    notes       text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (source_id, target_id, relation),
    CHECK (source_id <> target_id)
);
-- The blast-radius walk follows target → source, so index the target side.
CREATE INDEX ci_relationships_target_idx ON ci_relationships (target_id, relation);
CREATE INDEX ci_relationships_source_idx ON ci_relationships (source_id, relation);

-- Business services: the graph roots customers care about. Each service points
-- at its service-class CI plus the SLA policy and people that own it.
CREATE TABLE business_services (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name           citext NOT NULL,
    description    text NOT NULL DEFAULT '',
    ci_id          uuid NOT NULL REFERENCES configuration_items(id) ON DELETE CASCADE,
    criticality    text NOT NULL DEFAULT 'unknown'
                   CHECK (criticality IN ('critical', 'high', 'medium', 'low', 'unknown')),
    owner_id       uuid REFERENCES users(id) ON DELETE SET NULL,
    sla_policy_id  uuid REFERENCES sla_policies(id) ON DELETE SET NULL,
    is_active      boolean NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX business_services_tenant_idx ON business_services (tenant_id);

-- Planned downtime. Day 7's change scheduler matches these against change
-- windows for conflict detection; scoped per CI (a window on postgres-primary
-- shadows everything that depends on it).
CREATE TABLE maintenance_windows (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name         citext NOT NULL,
    description  text NOT NULL DEFAULT '',
    kind         text NOT NULL DEFAULT 'planned' CHECK (kind IN ('planned', 'emergency')),
    start_at     timestamptz NOT NULL,
    end_at       timestamptz NOT NULL,
    ci_ids       uuid[] NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    CHECK (end_at > start_at)
);
CREATE INDEX maintenance_windows_tenant_idx ON maintenance_windows (tenant_id, start_at);

-- Asset ledger. An asset is the money-shaped twin of a CI (this laptop runs
-- that VM): lifecycle state, vendor paper, cost.
CREATE TABLE assets (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    asset_tag       citext NOT NULL,
    name            text NOT NULL,
    class           text NOT NULL DEFAULT 'hardware' CHECK (class IN
                    ('hardware', 'software', 'network', 'cloud', 'furniture', 'other')),
    serial_number   text NOT NULL DEFAULT '',
    model           text NOT NULL DEFAULT '',
    vendor          text NOT NULL DEFAULT '',
    status          text NOT NULL DEFAULT 'procured' CHECK (status IN
                    ('procured', 'deployed', 'in_maintenance', 'retired')),
    ci_id           uuid REFERENCES configuration_items(id) ON DELETE SET NULL,
    assigned_to     uuid REFERENCES users(id) ON DELETE SET NULL,
    location        text NOT NULL DEFAULT '',
    cost_center     text NOT NULL DEFAULT '',
    purchase_date   date,
    warranty_expiry date,
    cost            numeric(12,2) NOT NULL DEFAULT 0,
    depreciation    jsonb NOT NULL DEFAULT '{}'::jsonb,
    contract_id     uuid,   -- FK added after contracts exists
    notes           text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, asset_tag)
);
CREATE INDEX assets_tenant_idx ON assets (tenant_id, status);

CREATE TABLE contracts (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    number      citext NOT NULL,
    title       text NOT NULL,
    vendor      text NOT NULL DEFAULT '',
    kind        text NOT NULL DEFAULT 'support' CHECK (kind IN ('support', 'license', 'lease', 'service')),
    start_date  date,
    end_date    date,
    value       numeric(12,2) NOT NULL DEFAULT 0,
    auto_renew  boolean NOT NULL DEFAULT false,
    owner_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    notes       text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, number)
);
ALTER TABLE assets
    ADD CONSTRAINT assets_contract_fk FOREIGN KEY (contract_id)
    REFERENCES contracts(id) ON DELETE SET NULL;

CREATE TABLE licenses (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name         citext NOT NULL,
    publisher    text NOT NULL DEFAULT '',
    part_number  text NOT NULL DEFAULT '',
    kind         text NOT NULL DEFAULT 'per_device' CHECK (kind IN ('per_user', 'per_device', 'per_core', 'site')),
    seats        integer NOT NULL DEFAULT 1 CHECK (seats > 0),
    used_seats   integer NOT NULL DEFAULT 0 CHECK (used_seats >= 0),
    expiry_date  date,
    cost         numeric(12,2) NOT NULL DEFAULT 0,
    contract_id  uuid REFERENCES contracts(id) ON DELETE SET NULL,
    notes        text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);

-- Ticket ↔ CI: "this incident is about that database". Powers the CI's related
-- tickets panel and the incident → affected services view.
CREATE TABLE ticket_ci_links (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    ci_id       uuid NOT NULL REFERENCES configuration_items(id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (ticket_id, ci_id)
);
CREATE INDEX ticket_ci_links_ci_idx ON ticket_ci_links (tenant_id, ci_id);

-- +goose Down
DROP TABLE IF EXISTS ticket_ci_links;
DROP TABLE IF EXISTS licenses;
DROP TABLE IF EXISTS assets;
DROP TABLE IF EXISTS contracts;
DROP TABLE IF EXISTS maintenance_windows;
DROP TABLE IF EXISTS business_services;
DROP TABLE IF EXISTS ci_relationships;
DROP TABLE IF EXISTS configuration_items;
DROP TABLE IF EXISTS ci_types;
SELECT install_updated_at();
