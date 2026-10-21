-- Day 5: SLA engine — business calendars, policies, per-ticket timers, and the
-- breach audit trail.
--
-- Timers are deterministic instead of counting: a timer stores its anchor and the
-- calendar-advanced due_at, so a crash changes nothing — the worker only watches
-- clocks and reacts. Pause freezes the calendar-remaining budget; resume re-anchors
-- from "now", which is what makes pause/resume exact on odd calendars.
-- +goose Up

-- Working-hours definitions. hours maps lowercase weekdays to interval lists:
--   {"mon":[{"start":"08:00","end":"12:00"},{"start":"13:00","end":"17:00"}], ...}
-- Times are local wall-clock in `timezone`; exceptions override whole days.
CREATE TABLE sla_calendars (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    description text NOT NULL DEFAULT '',
    timezone    text NOT NULL DEFAULT 'UTC' CHECK (timezone <> ''),
    hours       jsonb NOT NULL DEFAULT '{}'::jsonb,
    is_active   boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX sla_calendars_tenant_idx ON sla_calendars (tenant_id);

-- Per-day overrides: kind 'off' closes an otherwise working day (holidays),
-- kind 'work' opens a rest day, optionally with its own hours (a Saturday shift).
CREATE TABLE calendar_exceptions (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    calendar_id uuid NOT NULL REFERENCES sla_calendars(id) ON DELETE CASCADE,
    day         date NOT NULL,
    name        text NOT NULL DEFAULT '',
    kind        text NOT NULL DEFAULT 'off' CHECK (kind IN ('off', 'work')),
    hours       jsonb,
    UNIQUE (calendar_id, day)
);
CREATE INDEX calendar_exceptions_tenant_idx ON calendar_exceptions (tenant_id, day);

-- Policies carry the same guard-DSL conditions as workflow guards and routing
-- rules. The first active policy (by sort) that matches and defines at least one
-- target owns the ticket's timers. A null calendar means 24x7.
CREATE TABLE sla_policies (
    id                  uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id           uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name                citext NOT NULL,
    description         text NOT NULL DEFAULT '',
    sort                integer NOT NULL DEFAULT 100,
    is_active           boolean NOT NULL DEFAULT true,
    conditions          jsonb NOT NULL DEFAULT '[]'::jsonb,
    calendar_id         uuid REFERENCES sla_calendars(id) ON DELETE SET NULL,
    first_response_mins integer CHECK (first_response_mins > 0),
    first_fix_mins      integer CHECK (first_fix_mins > 0),
    resolution_mins     integer CHECK (resolution_mins > 0),
    warn_percent        integer NOT NULL DEFAULT 75 CHECK (warn_percent BETWEEN 1 AND 99),
    -- extra status names that pause timers, on top of the built-in "pending" rule
    pause_statuses      text[] NOT NULL DEFAULT '{}',
    -- breach reactions, both optional: reassign to this group's queue and/or bump
    escalate_group      citext,
    escalate_priority   text CHECK (escalate_priority IN ('critical', 'high', 'medium', 'low')),
    created_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    CHECK (first_response_mins IS NOT NULL OR first_fix_mins IS NOT NULL OR resolution_mins IS NOT NULL)
);
CREATE INDEX sla_policies_tenant_idx ON sla_policies (tenant_id, sort);

-- One timer per ticket per phase. state machine:
--   running → paused (status pending) → running → completed
--           → cancelled (policy deleted / recomputed)
-- breached_at / warned_at are one-shot stamps; completed_late is derived
-- (completed_at > breached_at) rather than stored so it can never disagree.
CREATE TABLE sla_timers (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id     uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    policy_id     uuid NOT NULL REFERENCES sla_policies(id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('first_response', 'first_fix', 'resolution')),
    anchor_at     timestamptz NOT NULL,
    target_ms     bigint NOT NULL CHECK (target_ms > 0),
    -- business-time budget left, accurate while paused; live timers compute from
    -- now→due_at over the calendar at read time.
    remaining_ms  bigint NOT NULL,
    state         text NOT NULL DEFAULT 'running'
                  CHECK (state IN ('running', 'paused', 'completed', 'cancelled')),
    due_at        timestamptz,
    warn_at       timestamptz,
    warned_at     timestamptz,
    breached_at   timestamptz,
    paused_at     timestamptz,
    completed_at  timestamptz,
    created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (ticket_id, kind)
);
-- The worker's watch list: only running timers have a clock worth indexing.
CREATE INDEX sla_timers_due_idx ON sla_timers (due_at) WHERE state = 'running';
CREATE INDEX sla_timers_warn_idx ON sla_timers (warn_at) WHERE state = 'running' AND warned_at IS NULL;
CREATE INDEX sla_timers_ticket_idx ON sla_timers (tenant_id, ticket_id);
CREATE INDEX sla_timers_policy_idx ON sla_timers (policy_id);

-- Append-only audit of every timer transition and breach action (who/what was
-- escalated). Reporting reads completed/breached stamps off timers; this is the
-- "why did it breach" trail.
CREATE TABLE sla_events (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    timer_id    uuid,
    policy_name text NOT NULL DEFAULT '',
    kind        text NOT NULL DEFAULT '',
    event       text NOT NULL,
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,
    at          timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX sla_events_ticket_idx ON sla_events (tenant_id, ticket_id, at);

-- +goose Down
DROP TABLE IF EXISTS sla_events;
DROP TABLE IF EXISTS sla_timers;
DROP TABLE IF EXISTS sla_policies;
DROP TABLE IF EXISTS calendar_exceptions;
DROP TABLE IF EXISTS sla_calendars;
SELECT install_updated_at();
