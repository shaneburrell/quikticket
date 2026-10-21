-- +goose Up
-- Day 8: request catalog, knowledge base, and the AI layer's memory.

-- ============================================================================
-- Request catalog
-- ============================================================================

CREATE TABLE catalog_categories (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    description text NOT NULL DEFAULT '',
    icon        text NOT NULL DEFAULT '',
    sort_order  int  NOT NULL DEFAULT 100,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX catalog_categories_tenant_idx ON catalog_categories (tenant_id, sort_order);

-- A catalog item is a product: what the requester fills (form_schema, a JSON
-- Schema subset rendered as a dynamic form), what it costs, who may order it
-- (entitlements), and what fulfillment produces (child tickets and/or a
-- change from a standard model). generation is normalized in the service.
CREATE TABLE catalog_items (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    category_id   uuid REFERENCES catalog_categories(id) ON DELETE SET NULL,
    name          citext NOT NULL,
    description   text NOT NULL DEFAULT '',
    icon          text NOT NULL DEFAULT '',
    form_schema   jsonb NOT NULL DEFAULT '{}'::jsonb,
    price_cents   bigint NOT NULL DEFAULT 0,
    cost_center   text NOT NULL DEFAULT '',
    -- [{kind: 'role'|'group'|'manager', ref: 'agent'|group-name|''}] — empty = everyone
    entitlements  jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- [{desc, group?, due_hours?}] task list stamped onto each ordered line
    fulfillment   jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- '' (tasks only) | 'ticket' (one child ticket per line) | 'change' (draft change from model)
    generates     text NOT NULL DEFAULT 'ticket' CHECK (generates IN ('', 'ticket', 'change')),
    generate_config jsonb NOT NULL DEFAULT '{}'::jsonb, -- {ticket_type, assignment_group} or {change_model}
    approval_required boolean NOT NULL DEFAULT true,
    is_active     boolean NOT NULL DEFAULT true,
    created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);
CREATE INDEX catalog_items_tenant_idx ON catalog_items (tenant_id, category_id);

-- One counter per tenant keeps ORD- numbers dense without touching the shared
-- ticket counter (requests get real REQ- tickets; orders are the paperwork).
CREATE TABLE catalog_counters (
    tenant_id   uuid PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_number bigint NOT NULL DEFAULT 1000
);

CREATE TABLE catalog_orders (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    number         text NOT NULL,
    requester_id   uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    state          text NOT NULL DEFAULT 'pending_approval'
                   CHECK (state IN ('pending_approval', 'fulfillment', 'rejected', 'fulfilled', 'cancelled')),
    reason         text NOT NULL DEFAULT '',
    cost_cents     bigint NOT NULL DEFAULT 0,
    request_ticket_id uuid REFERENCES tickets(id) ON DELETE SET NULL, -- parent REQ-
    approved_at    timestamptz,
    fulfilled_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, number)
);
CREATE INDEX catalog_orders_tenant_idx ON catalog_orders (tenant_id, state, created_at DESC);
CREATE INDEX catalog_orders_requester_idx ON catalog_orders (tenant_id, requester_id, created_at DESC);

CREATE TABLE catalog_order_items (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    order_id    uuid NOT NULL REFERENCES catalog_orders(id) ON DELETE CASCADE,
    item_id     uuid REFERENCES catalog_items(id) ON DELETE SET NULL,
    item_name   text NOT NULL,           -- snapshot: items can be retired
    quantity    int NOT NULL DEFAULT 1 CHECK (quantity > 0),
    form_data   jsonb NOT NULL DEFAULT '{}'::jsonb,
    tasks       jsonb NOT NULL DEFAULT '[]'::jsonb, -- stamped fulfillment [{desc, done, ticket_id?}]
    state       text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'fulfilled', 'cancelled')),
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX catalog_order_items_order_idx ON catalog_order_items (order_id);

CREATE TABLE catalog_audit (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    order_id    uuid NOT NULL REFERENCES catalog_orders(id) ON DELETE CASCADE,
    actor_id    uuid REFERENCES users(id) ON DELETE SET NULL,
    action      text NOT NULL,
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX catalog_audit_order_idx ON catalog_audit (order_id, created_at);

-- ============================================================================
-- Knowledge base
-- ============================================================================

CREATE TABLE kb_spaces (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name        citext NOT NULL,
    description text NOT NULL DEFAULT '',
    is_private  boolean NOT NULL DEFAULT false, -- private spaces: staff only (kb:write implies staff)
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);

CREATE TABLE kb_articles (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    space_id        uuid NOT NULL REFERENCES kb_spaces(id) ON DELETE CASCADE,
    number          text NOT NULL,               -- KB-1001+, stable across versions
    slug            citext NOT NULL,
    title           text NOT NULL,
    body            text NOT NULL DEFAULT '',    -- markdown
    state           text NOT NULL DEFAULT 'draft' CHECK (state IN
                    ('draft', 'in_review', 'approved', 'published', 'archived')),
    version         int NOT NULL DEFAULT 1,      -- bumps on every stored revision
    author_id       uuid REFERENCES users(id) ON DELETE SET NULL,
    published_at    timestamptz,
    review_due      date,                        -- optional review cadence
    views           int NOT NULL DEFAULT 0,
    helpful_yes     int NOT NULL DEFAULT 0,
    helpful_no      int NOT NULL DEFAULT 0,
    ci_ids          uuid[] NOT NULL DEFAULT '{}',
    ticket_types    text[] NOT NULL DEFAULT '{}', -- which ticket types this article serves
    search_vector   tsvector NOT NULL DEFAULT ''::tsvector,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, slug),
    UNIQUE (tenant_id, number)
);
CREATE INDEX kb_articles_tenant_idx ON kb_articles (tenant_id, state, updated_at DESC);
CREATE INDEX kb_articles_space_idx ON kb_articles (space_id, state);
CREATE INDEX kb_articles_search_idx ON kb_articles USING GIN (search_vector);

-- Every stored revision, including the current one, so a published edit keeps
-- its history and a rollback is a copy, not a time machine.
CREATE TABLE kb_article_versions (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    article_id    uuid NOT NULL REFERENCES kb_articles(id) ON DELETE CASCADE,
    version       int NOT NULL,
    title         text NOT NULL,
    body          text NOT NULL DEFAULT '',
    changed_by    uuid REFERENCES users(id) ON DELETE SET NULL,
    change_note   text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (article_id, version)
);

CREATE TABLE kb_views (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    article_id  uuid NOT NULL REFERENCES kb_articles(id) ON DELETE CASCADE,
    viewer_id   uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX kb_views_article_idx ON kb_views (article_id, created_at);

-- FTS over title+body, trigger-maintained (same lesson as tickets: generated
-- columns demand IMMUTABLE, array_to_string is only STABLE).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION refresh_kb_article_vector() RETURNS trigger AS $$
BEGIN
    NEW.search_vector :=
        setweight(to_tsvector('english', coalesce(NEW.title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(NEW.body, '')), 'B');
    RETURN NEW;
END $$ LANGUAGE plpgsql;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER kb_articles_vector_trg
BEFORE INSERT OR UPDATE OF title, body ON kb_articles
FOR EACH ROW EXECUTE FUNCTION refresh_kb_article_vector();
-- +goose StatementEnd

CREATE TABLE kb_counters (
    tenant_id   uuid PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_number bigint NOT NULL DEFAULT 1000
);

-- ============================================================================
-- AI layer memory
-- ============================================================================

-- Polymorphic embedding store: one current vector per (entity, model). The
-- worker fills it lazily (EmbedOnce tick + `quikticket ai ingest` backfill),
-- so ticket mutations never wait on a provider. Rows vanish with their entity;
-- a content_hash (sha256 of embedded text) makes re-embedding cheap to decide.
CREATE TABLE ai_embeddings (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    entity_type   text NOT NULL CHECK (entity_type IN ('ticket', 'kb_article')),
    entity_id     uuid NOT NULL,
    model         text NOT NULL,
    dims          int  NOT NULL,
    content_hash  text NOT NULL,
    embedding     vector(1536) NOT NULL,
    updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, entity_type, entity_id, model)
);
CREATE INDEX ai_embeddings_entity_idx ON ai_embeddings (tenant_id, entity_type, content_hash);
CREATE INDEX ai_embeddings_vector_idx ON ai_embeddings
    USING hnsw (embedding vector_cosine_ops);

-- Triage suggestions an agent/analyst asked for, kept so "dedupe hints" are
-- auditable and the MCP tool is not a black box.
CREATE TABLE ai_triage_log (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    asked_by    uuid REFERENCES users(id) ON DELETE SET NULL,
    engine      text NOT NULL,          -- 'llm' | 'keywords'
    suggestion  jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ai_triage_log_ticket_idx ON ai_triage_log (ticket_id, created_at);

-- ============================================================================
-- Catalog notification fan-out hooks (mirrors change.submitted payloads)
-- ============================================================================

-- Outbox event kinds emitted by the catalog service:
--   catalog.order_requested {order_id, number, reason, recipients[]}
--   catalog.order_approved  {order_id, number, reason, requester, recipients[]}
--   catalog.order_rejected  {order_id, number, reason, requester, recipients[]}
--   catalog.order_fulfilled {order_id, number, reason, requester, tickets[]}
-- (documented here; emitted from Go).

-- +goose Down
DROP TABLE IF EXISTS ai_triage_log;
DROP TABLE IF EXISTS ai_embeddings;
DROP TABLE IF EXISTS kb_counters;
DROP TABLE IF EXISTS kb_views;
DROP TRIGGER IF EXISTS kb_articles_vector_trg ON kb_articles;
DROP FUNCTION IF EXISTS refresh_kb_article_vector();
DROP TABLE IF EXISTS kb_article_versions;
DROP TABLE IF EXISTS kb_articles;
DROP TABLE IF EXISTS kb_spaces;
DROP TABLE IF EXISTS catalog_audit;
DROP TABLE IF EXISTS catalog_order_items;
DROP TABLE IF EXISTS catalog_orders;
DROP TABLE IF EXISTS catalog_counters;
DROP TABLE IF EXISTS catalog_items;
DROP TABLE IF EXISTS catalog_categories;
