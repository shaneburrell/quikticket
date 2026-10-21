-- Day 7: change management on top of the generic approval engine.
--
-- The approval engine is entity-agnostic (entity_type + entity_id) so Day 8's
-- catalog requests reuse it verbatim. Changes carry the ITSM paper — risk,
-- impact, plans, CAB states — and delegate every "may we?" question to an
-- approval request built from the risk × impact matrix.
-- +goose Up

-- One approval journey per (entity_type, entity_id) that is not historical.
-- state is derived by the engine as steps complete: any reject rejects, every
-- required step approving approves.
CREATE TABLE approval_requests (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    entity_type  text NOT NULL,            -- 'change' today, 'request' in Day 8
    entity_id    uuid NOT NULL,
    subject      text NOT NULL DEFAULT '',
    mode         text NOT NULL DEFAULT 'sequential' CHECK (mode IN ('sequential', 'parallel')),
    state        text NOT NULL DEFAULT 'pending'
                 CHECK (state IN ('pending', 'approved', 'rejected', 'cancelled', 'expired')),
    requested_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    decided_at   timestamptz,
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX approval_requests_entity_idx ON approval_requests (tenant_id, entity_type, entity_id);
CREATE INDEX approval_requests_open_idx ON approval_requests (tenant_id, state) WHERE state = 'pending';

-- One step row per candidate decision slot. approver_kind 'user' scopes the
-- step to one person; 'role' expands at decision time through memberships, so
-- "any manager may approve" never freezes a name. Sequential requests activate
-- one step at a time (next_no = lowest waiting); parallel activate all at once.
CREATE TABLE approval_steps (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    request_id     uuid NOT NULL REFERENCES approval_requests(id) ON DELETE CASCADE,
    step_no        integer NOT NULL,
    label          text NOT NULL DEFAULT '',
    approver_kind  text NOT NULL CHECK (approver_kind IN ('user', 'role')),
    approver_ref   text NOT NULL,          -- user id or role name ('manager')
    quorum         integer NOT NULL DEFAULT 1 CHECK (quorum > 0),
    state          text NOT NULL DEFAULT 'waiting'
                   CHECK (state IN ('waiting', 'active', 'approved', 'rejected', 'skipped', 'expired')),
    due_at         timestamptz,
    escalated_at   timestamptz,
    escalate_role  citext NOT NULL DEFAULT 'manager',
    decided_at     timestamptz,
    decision_note  text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (request_id, step_no)
);
CREATE INDEX approval_steps_pending_idx ON approval_steps (tenant_id, state, due_at);

-- Every decision, so the audit trail survives step edits and shows quorum math.
CREATE TABLE approval_decisions (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    step_id     uuid NOT NULL REFERENCES approval_steps(id) ON DELETE CASCADE,
    actor_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    decision    text NOT NULL CHECK (decision IN ('approved', 'rejected')),
    comment     text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (step_id, actor_id)
);

CREATE TABLE change_models (
    id                 uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id          uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name               citext NOT NULL,
    description        text NOT NULL DEFAULT '',
    risk_cap           text NOT NULL DEFAULT 'low' CHECK (risk_cap IN ('low', 'moderate')),
    max_duration_mins  integer NOT NULL DEFAULT 120 CHECK (max_duration_mins > 0),
    implementation_plan text NOT NULL DEFAULT '',
    backout_plan       text NOT NULL DEFAULT '',
    tasks              jsonb NOT NULL DEFAULT '[]'::jsonb,
    requires_approval  boolean NOT NULL DEFAULT false, -- false = true standard (pre-approved)
    is_active          boolean NOT NULL DEFAULT true,
    created_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX change_models_tenant_idx ON change_models (tenant_id);

CREATE TABLE releases (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name         citext NOT NULL,
    description  text NOT NULL DEFAULT '',
    planned_on   date,
    state        text NOT NULL DEFAULT 'planned'
                 CHECK (state IN ('planned', 'pending', 'completed', 'backlisted')),
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);

-- The change record. State machine (fixed, reviewed ITSM flow):
--   draft → assess → schedule → approve → implement → verify → review → closed
-- plus cancellations along the way. submit_for_approval builds the approval
-- request from the risk × impact matrix and moves assess → schedule → approve
-- (standard/emergency types shortcut where policy allows).
CREATE TABLE changes (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id         uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    number            citext NOT NULL,
    short_description text NOT NULL,
    description       text NOT NULL DEFAULT '',
    kind              text NOT NULL DEFAULT 'normal' CHECK (kind IN ('normal', 'standard', 'emergency')),
    state             text NOT NULL DEFAULT 'draft' CHECK (state IN
                      ('draft', 'assess', 'schedule', 'approve', 'implement', 'verify', 'review', 'closed', 'cancelled')),
    risk              text NOT NULL DEFAULT 'moderate' CHECK (risk IN ('low', 'moderate', 'high')),
    impact            text NOT NULL DEFAULT 'medium' CHECK (impact IN ('critical', 'high', 'medium', 'low')),
    ci_id             uuid REFERENCES configuration_items(id) ON DELETE SET NULL,
    model_id          uuid REFERENCES change_models(id) ON DELETE SET NULL,
    release_id        uuid REFERENCES releases(id) ON DELETE SET NULL,
    owner_id          uuid REFERENCES users(id) ON DELETE SET NULL,
    scheduled_start   timestamptz,
    scheduled_end     timestamptz,
    implementation_plan text NOT NULL DEFAULT '',
    backout_plan      text NOT NULL DEFAULT '',
    tasks             jsonb NOT NULL DEFAULT '[]'::jsonb,   -- [{desc,done}]
    verify_notes      text NOT NULL DEFAULT '',
    review_notes      text NOT NULL DEFAULT '',             -- post-implementation review
    conflict_report   jsonb NOT NULL DEFAULT '[]'::jsonb,   -- last conflict scan
    close_reason      text NOT NULL DEFAULT '',
    submitted_at      timestamptz,
    implemented_at    timestamptz,
    closed_at         timestamptz,
    created_by        uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, number),
    CHECK (scheduled_end IS NULL OR scheduled_start IS NULL OR scheduled_end > scheduled_start)
);
CREATE INDEX changes_tenant_state_idx ON changes (tenant_id, state);
CREATE INDEX changes_schedule_idx ON changes (tenant_id, scheduled_start);

-- Scope: a change touches its primary CI plus these. Conflict detection
-- expands one hop in each direction through ci_relationships (a window on the
-- host shadows a change on the VM).
CREATE TABLE change_ci_links (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    change_id   uuid NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
    ci_id       uuid NOT NULL REFERENCES configuration_items(id) ON DELETE CASCADE,
    PRIMARY KEY (change_id, ci_id)
);
CREATE INDEX change_ci_links_ci_idx ON change_ci_links (tenant_id, ci_id);

-- Append-only audit: every state move, approval, conflict scan, field edit.
CREATE TABLE change_audit (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    change_id   uuid NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
    actor_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    action      text NOT NULL,             -- created, transition, submitted, approved, ...
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX change_audit_change_idx ON change_audit (change_id, created_at);

-- Numbering: one CHG-#### counter per tenant, claimed in-tx at creation.
CREATE TABLE change_counters (
    tenant_id  uuid PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_value bigint NOT NULL DEFAULT 1000
);

SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS change_counters;
DROP TABLE IF EXISTS change_audit;
DROP TABLE IF EXISTS change_ci_links;
DROP TABLE IF EXISTS changes;
DROP TABLE IF EXISTS releases;
DROP TABLE IF EXISTS change_models;
DROP TABLE IF EXISTS approval_decisions;
DROP TABLE IF EXISTS approval_steps;
DROP TABLE IF EXISTS approval_requests;
SELECT install_updated_at();
