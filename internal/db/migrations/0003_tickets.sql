-- Ticket core: types with per-type workflows, the ticket aggregate itself, comments,
-- an immutable activity timeline, links, participants, attachments, admin-defined
-- fields, and the transactional outbox every module emits into.
--
-- Workflow states are data (not Go enums) so tenants can add states without a release.
-- Status is stored by name and validated with a composite foreign key onto the type's
-- workflow, which keeps a ticket from ever pointing at another type's state.
-- +goose Up

-- Ticket kinds. incident/service_request/problem ship in the seed; tenants add more.
CREATE TABLE ticket_types (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id        uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name             text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{1,39}$'),
    label            text NOT NULL,
    prefix           text NOT NULL CHECK (prefix ~ '^[A-Z]{2,8}$'),
    description      text NOT NULL DEFAULT '',
    is_incident      boolean NOT NULL DEFAULT false,
    default_priority text NOT NULL DEFAULT 'medium'
                     CHECK (default_priority IN ('critical', 'high', 'medium', 'low')),
    is_active        boolean NOT NULL DEFAULT true,
    sort             integer NOT NULL DEFAULT 0,
    created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name),
    UNIQUE (tenant_id, prefix)
);

-- Per (tenant, type) counter for human keys (INC-1001). Allocated inside the insert
-- transaction with an upsert, so two concurrent creates never share a number and a
-- rolled back create simply burns a number (harmless, and gaps are normal in ITSM).
CREATE TABLE ticket_counters (
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_type_id uuid NOT NULL REFERENCES ticket_types(id) ON DELETE CASCADE,
    last_value     bigint NOT NULL DEFAULT 1000,
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, ticket_type_id)
);

-- Workflow states per type. category is what dashboards and SLA care about:
-- open / pending (clock paused) / resolved / closed / canceled.
CREATE TABLE ticket_statuses (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_type_id uuid NOT NULL REFERENCES ticket_types(id) ON DELETE CASCADE,
    name           text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{1,39}$'),
    label          text NOT NULL,
    category       text NOT NULL DEFAULT 'open'
                   CHECK (category IN ('open', 'pending', 'resolved', 'closed', 'canceled')),
    is_default     boolean NOT NULL DEFAULT false,
    is_final       boolean NOT NULL DEFAULT false,
    sort           integer NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, ticket_type_id, name),
    UNIQUE (ticket_type_id, name)
);

-- Allowed edges between states. permission names the authz permission the actor must
-- hold; required_fields and conditions are evaluated in Go (internal/tickets/workflow.go)
-- so guards stay testable without a database round trip.
CREATE TABLE ticket_transitions (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_type_id  uuid NOT NULL REFERENCES ticket_types(id) ON DELETE CASCADE,
    from_status     text NOT NULL,
    to_status       text NOT NULL,
    label           text NOT NULL,
    permission      text NOT NULL DEFAULT 'tickets:transition',
    required_fields text[] NOT NULL DEFAULT '{}',
    conditions      jsonb NOT NULL DEFAULT '{}'::jsonb,
    comment_required boolean NOT NULL DEFAULT false,
    sort            integer NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, ticket_type_id, from_status, to_status),
    CHECK (from_status <> to_status)
);

-- Admin-defined custom fields. ticket_type_id NULL means "every type". Values live in
-- tickets.custom_fields (jsonb) so adding a field is an INSERT, not a migration.
CREATE TABLE ticket_fields (
    id                 uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id          uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_type_id     uuid REFERENCES ticket_types(id) ON DELETE CASCADE,
    key                text NOT NULL CHECK (key ~ '^[a-z][a-z0-9_]{1,39}$'),
    label              text NOT NULL,
    kind               text NOT NULL DEFAULT 'text'
                       CHECK (kind IN ('text', 'textarea', 'number', 'select',
                                        'multi_select', 'bool', 'date', 'user', 'email')),
    options            jsonb NOT NULL DEFAULT '[]'::jsonb,
    help_text          text NOT NULL DEFAULT '',
    default_value      text NOT NULL DEFAULT '',
    required_on_create boolean NOT NULL DEFAULT false,
    show_in_list       boolean NOT NULL DEFAULT false,
    is_active          boolean NOT NULL DEFAULT true,
    sort               integer NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at         timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE UNIQUE INDEX ticket_fields_global_key_idx ON ticket_fields (tenant_id, key)
    WHERE ticket_type_id IS NULL;
CREATE UNIQUE INDEX ticket_fields_type_key_idx ON ticket_fields (tenant_id, ticket_type_id, key)
    WHERE ticket_type_id IS NOT NULL;
CREATE INDEX ticket_fields_type_idx ON ticket_fields (tenant_id, ticket_type_id) WHERE is_active;

CREATE TABLE tickets (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id         uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_type_id    uuid NOT NULL REFERENCES ticket_types(id) ON DELETE RESTRICT,
    number            text NOT NULL,
    status            text NOT NULL,
    title             text NOT NULL CHECK (char_length(title) BETWEEN 3 AND 300),
    description       text NOT NULL DEFAULT '',
    impact            text NOT NULL DEFAULT 'medium'
                      CHECK (impact IN ('critical', 'high', 'medium', 'low')),
    urgency           text NOT NULL DEFAULT 'medium'
                      CHECK (urgency IN ('critical', 'high', 'medium', 'low')),
    priority          text NOT NULL DEFAULT 'medium'
                      CHECK (priority IN ('critical', 'high', 'medium', 'low')),
    category          text NOT NULL DEFAULT '',
    subcategory       text NOT NULL DEFAULT '',
    tags              text[] NOT NULL DEFAULT '{}',
    custom_fields     jsonb NOT NULL DEFAULT '{}'::jsonb,
    requester_id      uuid REFERENCES users(id) ON DELETE SET NULL,
    assignee_id       uuid REFERENCES users(id) ON DELETE SET NULL,
    opened_by         uuid REFERENCES users(id) ON DELETE SET NULL,
    source            text NOT NULL DEFAULT 'api'
                      CHECK (source IN ('portal', 'email', 'api', 'mcp', 'phone', 'chat', 'import')),
    -- Timeline stamps SLA and dashboards read constantly. Keeping them on the row is a
    -- deliberate denormalisation: recomputing them from the timeline is a table scan.
    first_response_at timestamptz,
    due_at            timestamptz,
    resolved_at       timestamptz,
    resolved_by       uuid REFERENCES users(id) ON DELETE SET NULL,
    closed_at         timestamptz,
    closed_by         uuid REFERENCES users(id) ON DELETE SET NULL,
    snoozed_until     timestamptz,
    version           integer NOT NULL DEFAULT 1,
    -- Full text: title is weighted highest, then description/number, then tags. A trigger
    -- maintains it rather than a generated column, because array_to_string(tags) is only
    -- STABLE and generation expressions demand IMMUTABLE functions.
    search_vector     tsvector NOT NULL DEFAULT ''::tsvector,
    -- Maintained by trigger: comments get the lowest weight but must stay searchable.
    comment_vector    tsvector NOT NULL DEFAULT ''::tsvector,
    created_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, number),
    FOREIGN KEY (ticket_type_id, status) REFERENCES ticket_statuses (ticket_type_id, name)
);

CREATE INDEX tickets_tenant_status_idx ON tickets (tenant_id, status, id DESC);
CREATE INDEX tickets_tenant_assignee_idx ON tickets (tenant_id, assignee_id, status);
CREATE INDEX tickets_tenant_requester_idx ON tickets (tenant_id, requester_id, id DESC);
CREATE INDEX tickets_tenant_created_idx ON tickets (tenant_id, created_at DESC, id DESC);
CREATE INDEX tickets_tenant_updated_idx ON tickets (tenant_id, updated_at DESC, id DESC);
CREATE INDEX tickets_tenant_priority_idx ON tickets (tenant_id, priority, created_at);
CREATE INDEX tickets_tags_idx ON tickets USING GIN (tags);
CREATE INDEX tickets_custom_idx ON tickets USING GIN (custom_fields jsonb_path_ops);
CREATE INDEX tickets_search_idx ON tickets USING GIN ((search_vector || comment_vector));

CREATE TABLE ticket_comments (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id    uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    author_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    author_email citext NOT NULL DEFAULT '',
    body         text NOT NULL CHECK (char_length(body) > 0),
    visibility   text NOT NULL DEFAULT 'public' CHECK (visibility IN ('public', 'internal')),
    kind         text NOT NULL DEFAULT 'comment'
                 CHECK (kind IN ('comment', 'work_note', 'system', 'request')),
    edited_at    timestamptz,
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at   timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ticket_comments_ticket_idx ON ticket_comments (ticket_id, created_at);
CREATE INDEX ticket_comments_tenant_idx ON ticket_comments (tenant_id, created_at);

-- Immutable timeline of everything that happened to a ticket. Never updated, never
-- deleted with the ticket's contents rewritten: this is the audit trail agents quote.
CREATE TABLE ticket_activities (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    actor_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    actor_email citext NOT NULL DEFAULT '',
    via         text NOT NULL DEFAULT 'api',
    action      text NOT NULL,
    field       text NOT NULL DEFAULT '',
    old_value   text NOT NULL DEFAULT '',
    new_value   text NOT NULL DEFAULT '',
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ticket_activities_ticket_idx ON ticket_activities (ticket_id, created_at);
CREATE INDEX ticket_activities_tenant_idx ON ticket_activities (tenant_id, created_at);

-- Relationships between tickets. Stored in one direction only: the API offers the
-- inverse name when reading (a `child_of` row is reported as `parent_of` on the target).
CREATE TABLE ticket_links (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    source_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    target_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    kind       text NOT NULL
               CHECK (kind IN ('parent_of', 'child_of', 'related_to', 'duplicate_of', 'caused_by')),
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, source_id, target_id, kind),
    CHECK (source_id <> target_id)
);
-- At most one parent per ticket, and a duplicate points at exactly one original.
CREATE UNIQUE INDEX ticket_links_one_parent_idx ON ticket_links (tenant_id, source_id)
    WHERE kind = 'child_of';
CREATE UNIQUE INDEX ticket_links_one_duplicate_idx ON ticket_links (tenant_id, source_id)
    WHERE kind = 'duplicate_of';
CREATE INDEX ticket_links_target_idx ON ticket_links (tenant_id, target_id);

-- Everyone who follows a ticket. The requester is a participant too, which keeps
-- "my tickets" and notification fan-out to a single join.
CREATE TABLE ticket_participants (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role        text NOT NULL DEFAULT 'watcher'
                CHECK (role IN ('requester', 'watcher', 'participant', 'sla_owner')),
    last_seen_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (ticket_id, user_id)
);
CREATE INDEX ticket_participants_user_idx ON ticket_participants (tenant_id, user_id);

CREATE TABLE ticket_attachments (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id    uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    comment_id   uuid REFERENCES ticket_comments(id) ON DELETE SET NULL,
    file_name    text NOT NULL,
    content_type text NOT NULL DEFAULT 'application/octet-stream',
    size_bytes   bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    sha256       text NOT NULL,
    storage_key  text NOT NULL UNIQUE,
    uploaded_by  uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ticket_attachments_ticket_idx ON ticket_attachments (ticket_id);

-- Transactional outbox: mutations write their event here in the same transaction, and
-- the worker publishes/retries outside the transaction. Replaces Kafka for MVP scale.
CREATE TABLE outbox_events (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    aggregate_type text NOT NULL,
    aggregate_id   text NOT NULL,
    event_type     text NOT NULL,
    payload        jsonb NOT NULL DEFAULT '{}'::jsonb,
    headers        jsonb NOT NULL DEFAULT '{}'::jsonb,
    available_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    attempts       integer NOT NULL DEFAULT 0,
    last_error     text NOT NULL DEFAULT '',
    processed_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX outbox_events_pending_idx ON outbox_events (available_at)
    WHERE processed_at IS NULL;
CREATE INDEX outbox_events_aggregate_idx ON outbox_events (aggregate_type, aggregate_id, created_at DESC);

-- Rebuild the searchable comment text whenever comments change. The scalar subquery is
-- deliberate: after the last comment is deleted there are no rows to aggregate, and the
-- vector has to go back to empty rather than keep stale text.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION refresh_ticket_comment_vector()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    ticket uuid;
BEGIN
    ticket := CASE WHEN TG_OP = 'DELETE' THEN OLD.ticket_id ELSE NEW.ticket_id END;

    UPDATE tickets t
    SET comment_vector = (
        SELECT coalesce(
                   setweight(to_tsvector('simple', coalesce(string_agg(c.body, ' '), '')), 'C'),
                   ''::tsvector)
        FROM ticket_comments c
        WHERE c.ticket_id = ticket
    )
    WHERE t.id = ticket;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ticket_comments_vector_trigger
AFTER INSERT OR UPDATE OR DELETE ON ticket_comments
FOR EACH ROW EXECUTE FUNCTION refresh_ticket_comment_vector();

-- The ticket's own weights. Kept in a trigger (not a generated column) because
-- array_to_string(tags) is STABLE, and generation expressions require IMMUTABLE.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION refresh_ticket_search_vector()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.search_vector :=
        setweight(to_tsvector('simple', coalesce(NEW.title, '')), 'A') ||
        setweight(to_tsvector('simple', coalesce(NEW.description, '')), 'B') ||
        setweight(to_tsvector('simple', 'inc ' || NEW.number), 'B') ||
        setweight(to_tsvector('simple', coalesce(array_to_string(NEW.tags, ' '), '')), 'C');
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tickets_search_trigger
BEFORE INSERT OR UPDATE ON tickets
FOR EACH ROW EXECUTE FUNCTION refresh_ticket_search_vector();

-- Same helper the earlier migrations use: (re)installs the updated_at trigger on every
-- table that has the column, so new tables here do not need hand-written triggers.
SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS outbox_events;
DROP TABLE IF EXISTS ticket_attachments;
DROP TABLE IF EXISTS ticket_participants;
DROP TABLE IF EXISTS ticket_links;
DROP TABLE IF EXISTS ticket_activities;
DROP TABLE IF EXISTS ticket_comments;
DROP TABLE IF EXISTS tickets;
DROP TABLE IF EXISTS ticket_fields;
DROP TABLE IF EXISTS ticket_transitions;
DROP TABLE IF EXISTS ticket_statuses;
DROP TABLE IF EXISTS ticket_counters;
DROP TABLE IF EXISTS ticket_types;
DROP FUNCTION IF EXISTS refresh_ticket_comment_vector();
DROP FUNCTION IF EXISTS refresh_ticket_search_vector();
