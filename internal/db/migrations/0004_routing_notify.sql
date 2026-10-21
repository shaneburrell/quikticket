-- Day 4: assignment groups, queues, routing rules, and the notification spine
-- (in-app inbox + channel deliveries + outbound webhooks).
--
-- Routing decisions are data: ordered rules with conditions (same shape as workflow
-- guards) and actions evaluated inside the ticket-create transaction, so a ticket is
-- never visible as "unrouted" to anyone. Notifications fan out from the outbox via
-- the worker; in-app rows double as the audit trail of who was told what.
-- +goose Up

-- Teams. strategy decides who gets the next routed ticket; on_call is a simple
-- rotation blob ({"users":[…],"rotate":"daily|weekly","anchor":"YYYY-MM-DD"}) —
-- v1 rotation arithmetic lives in Go where it can be unit tested.
CREATE TABLE groups (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    description text NOT NULL DEFAULT '',
    strategy    text NOT NULL DEFAULT 'round_robin'
                CHECK (strategy IN ('manual', 'round_robin', 'least_loaded', 'on_call')),
    on_call     jsonb NOT NULL DEFAULT '{}'::jsonb,
    rr_counter  bigint NOT NULL DEFAULT 0,
    is_active   boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX groups_tenant_idx ON groups (tenant_id);

CREATE TABLE group_members (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    group_id    uuid NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    member_role text NOT NULL DEFAULT 'member' CHECK (member_role IN ('member', 'lead')),
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (group_id, user_id)
);
CREATE INDEX group_members_user_idx ON group_members (tenant_id, user_id);

-- Work buckets. A queue belongs to a group; tickets land here from routing rules
-- or from agents moving work by hand.
CREATE TABLE queues (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    description text NOT NULL DEFAULT '',
    group_id    uuid REFERENCES groups(id) ON DELETE SET NULL,
    is_active   boolean NOT NULL DEFAULT true,
    sort        integer NOT NULL DEFAULT 100,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX queues_tenant_idx ON queues (tenant_id, sort);

ALTER TABLE tickets ADD COLUMN queue_id uuid REFERENCES queues(id) ON DELETE SET NULL;
ALTER TABLE tickets ADD COLUMN group_id uuid REFERENCES groups(id) ON DELETE SET NULL;
CREATE INDEX tickets_queue_idx ON tickets (tenant_id, queue_id) WHERE queue_id IS NOT NULL;
CREATE INDEX tickets_group_idx ON tickets (tenant_id, group_id) WHERE group_id IS NOT NULL;

-- Ordered routing rules. conditions uses the workflow guard shape
-- ([{"field":"priority","op":"in","value":["critical"]}]); actions is
-- {"queue":name,"group":name,"assign":"group_strategy|round_robin|least_loaded|on_call|lead|keep",
--  "priority":level,"category":text,"fields":{custom…}}.
CREATE TABLE routing_rules (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name           citext NOT NULL,
    description    text NOT NULL DEFAULT '',
    sort           integer NOT NULL DEFAULT 100,
    is_active      boolean NOT NULL DEFAULT true,
    stop_on_match  boolean NOT NULL DEFAULT true,
    conditions     jsonb NOT NULL DEFAULT '[]'::jsonb,
    actions        jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX routing_rules_order_idx ON routing_rules (tenant_id, sort);

-- In-app inbox: one row per person per thing they were told about. read_at null
-- drives the bell badge; the row is also the delivery audit answer to "was I
-- supposed to know?".
CREATE TABLE notifications (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind       text NOT NULL,
    title      text NOT NULL,
    body       text NOT NULL DEFAULT '',
    link       text NOT NULL DEFAULT '',
    ticket_id  uuid REFERENCES tickets(id) ON DELETE CASCADE,
    read_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX notifications_inbox_idx ON notifications (tenant_id, user_id, created_at DESC);
CREATE INDEX notifications_unread_idx ON notifications (user_id, created_at DESC) WHERE read_at IS NULL;

-- Per-user channel settings. quiet_hours defers (never drops) notifications;
-- digest governs how emails arrive: one per event, one per day, or none.
CREATE TABLE notification_prefs (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    channels    jsonb NOT NULL DEFAULT '{"in_app": true, "email": true}'::jsonb,
    digest      text NOT NULL DEFAULT 'instant' CHECK (digest IN ('instant', 'daily', 'off')),
    quiet_hours jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, user_id)
);

-- Outbound channel attempts with backoff. status doubles as the retry state:
-- 'deferred_quiet' and 'deferred_digest' rows simply carry a future next_attempt_at.
-- The content columns are denormalised on purpose: an email-only user (in_app off)
-- has no inbox row, and a queued email must keep the text it was born with even if
-- the ticket is renamed later. notification_id is nullable for exactly that case.
CREATE TABLE notification_deliveries (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id        uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    notification_id  uuid REFERENCES notifications(id) ON DELETE CASCADE,
    user_id          uuid REFERENCES users(id) ON DELETE CASCADE,
    channel          text NOT NULL,
    kind             text NOT NULL DEFAULT '',
    title            text NOT NULL DEFAULT '',
    body             text NOT NULL DEFAULT '',
    link             text NOT NULL DEFAULT '',
    target           text NOT NULL,
    status           text NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'sent', 'failed', 'skipped', 'dead')),
    next_attempt_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    attempts         integer NOT NULL DEFAULT 0,
    last_error       text NOT NULL DEFAULT '',
    sent_at          timestamptz,
    created_at       timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX notification_deliveries_due_idx ON notification_deliveries (next_attempt_at)
    WHERE status = 'pending';
CREATE INDEX notification_deliveries_digest_idx ON notification_deliveries (notification_id)
    WHERE status = 'pending';

-- Outbound webhooks: the "call my incident bot" integration, HMAC-signed, with the
-- same retry shape as email so one worker loop pattern covers both.
CREATE TABLE webhook_endpoints (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name            citext NOT NULL,
    url             text NOT NULL,
    secret          text NOT NULL DEFAULT '',
    events          text[] NOT NULL DEFAULT '{}',
    is_active       boolean NOT NULL DEFAULT true,
    last_error      text NOT NULL DEFAULT '',
    last_success_at timestamptz,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    CHECK (url ~ '^https?://')
);
CREATE INDEX webhook_endpoints_tenant_idx ON webhook_endpoints (tenant_id);

CREATE TABLE webhook_deliveries (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    endpoint_id     uuid NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    event_type      text NOT NULL,
    payload         jsonb NOT NULL,
    status          text NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'sent', 'failed', 'dead')),
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    attempts        integer NOT NULL DEFAULT 0,
    last_error      text NOT NULL DEFAULT '',
    response_status integer NOT NULL DEFAULT 0,
    sent_at         timestamptz,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX webhook_deliveries_due_idx ON webhook_deliveries (next_attempt_at)
    WHERE status = 'pending';

-- Keep updated_at honest on the new tables too.
SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS webhook_deliveries;
DROP TABLE IF EXISTS webhook_endpoints;
DROP TABLE IF EXISTS notification_deliveries;
DROP TABLE IF EXISTS notification_prefs;
DROP TABLE IF EXISTS notifications;
DROP TABLE IF EXISTS routing_rules;
ALTER TABLE tickets DROP COLUMN IF EXISTS group_id;
ALTER TABLE tickets DROP COLUMN IF EXISTS queue_id;
DROP TABLE IF EXISTS queues;
DROP TABLE IF EXISTS group_members;
DROP TABLE IF EXISTS groups;
