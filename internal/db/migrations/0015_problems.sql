-- +goose Up
-- 0015: ITIL problem management + major incident handling.
--
-- Problems are root-cause records: a PROB-#### record with a lifecycle
-- (new → assess → investigate → fix → known_error → closed), RCA evidence
-- (five_whys jsonb array, fishbone category→causes jsonb map), the linked
-- ticket group, and optionally a KB article promoted to known_error.
--
-- A major incident declaration sits on an incident ticket: one declaration
-- per ticket (unique), with a stakeholder comms log and post-incident
-- review tracking. A declaration cannot complete its PIR without notes,
-- same doctrine as change close needing a PIR note (Day 7).
--
-- New tenant tables get the shipped RLS treatment (0011 + 0014 semantics:
-- bound GUC strict, unbound pass through) and grants to quikticket_app.

CREATE TABLE problem_counters (
    tenant_id  uuid PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_value bigint NOT NULL DEFAULT 1000
);

CREATE TABLE problem_records (
    id                   uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id            uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    number               citext NOT NULL,
    title                text NOT NULL,
    status               text NOT NULL DEFAULT 'new'
                             CHECK (status IN ('new','assess','investigate','fix','known_error','closed')),
    severity             text NOT NULL DEFAULT 'medium'
                             CHECK (severity IN ('critical','high','medium','low')),
    detection_method     text NOT NULL DEFAULT '',
    cause                text NOT NULL DEFAULT '',
    -- RCA evidence. five_whys is [{"question","answer"}...] (the "5" is a
    -- guideline; the schema does not hard-cap). fishbone is
    -- {"category": ["cause", ...]} — the six-M skeleton is service policy,
    -- not a DB constraint.
    five_whys            jsonb NOT NULL DEFAULT '[]'::jsonb,
    fishbone             jsonb NOT NULL DEFAULT '{}'::jsonb,
    -- Entering status='known_error' requires an article (service-enforced);
    -- the KB article keeps its own space/lifecycle, kind flags it apart.
    known_error_article_id uuid REFERENCES kb_articles(id) ON DELETE SET NULL,
    change_ref           text NOT NULL DEFAULT '',
    owner_id             uuid REFERENCES users(id) ON DELETE SET NULL,
    created_by           uuid REFERENCES users(id) ON DELETE SET NULL,
    resolved_at          timestamptz,
    closed_at            timestamptz,
    version              integer NOT NULL DEFAULT 1,
    created_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, number)
);
CREATE INDEX problem_records_tenant_status_idx ON problem_records (tenant_id, status, created_at DESC);
CREATE INDEX problem_records_title_trgm_idx ON problem_records USING gin (title gin_trgm_ops);

CREATE TABLE problem_ticket_links (
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    problem_id uuid NOT NULL REFERENCES problem_records(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (problem_id, ticket_id)
);
CREATE INDEX problem_ticket_links_ticket_idx ON problem_ticket_links (tenant_id, ticket_id);

CREATE TABLE incident_declarations (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id        uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id        uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    severity         text NOT NULL CHECK (severity IN ('critical','high','medium','low')),
    impact_statement text NOT NULL DEFAULT '',
    commander_id     uuid REFERENCES users(id) ON DELETE SET NULL,
    declared_by      uuid REFERENCES users(id) ON DELETE SET NULL,
    declared_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    resolved_at      timestamptz,
    -- Post-incident review tracking: pending until someone with notes
    -- completes it. The declaration's open/closed state hangs off this,
    -- not a second status enum.
    pir_status       text NOT NULL DEFAULT 'pending' CHECK (pir_status IN ('pending','complete')),
    pir_notes        text NOT NULL DEFAULT '',
    pir_completed_by uuid REFERENCES users(id) ON DELETE SET NULL,
    pir_completed_at timestamptz,
    version          integer NOT NULL DEFAULT 1,
    created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, ticket_id)
);

CREATE TABLE incident_comms (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    declaration_id uuid NOT NULL REFERENCES incident_declarations(id) ON DELETE CASCADE,
    -- internal = incident crew notes; stakeholder = leadership/customer-
    -- success line; public = status-page grade. Only the kind is modelled;
    -- actual status-page publishing is out of MVP scope (integration stub
    -- territory, Day 14 box 2).
    kind           text NOT NULL DEFAULT 'stakeholder' CHECK (kind IN ('internal','stakeholder','public')),
    body           text NOT NULL,
    author_id      uuid REFERENCES users(id) ON DELETE SET NULL,
    posted_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX incident_comms_declaration_idx ON incident_comms (declaration_id, posted_at);

-- KB articles gain a kind so known errors surface in their own filter
-- everywhere articles do (search, MCP, web). Existing rows stay 'article'.
ALTER TABLE kb_articles ADD COLUMN kind text NOT NULL DEFAULT 'article' CHECK (kind IN ('article','known_error'));

-- RLS + grants for the new tenant tables (0014 semantics, inline so the
-- drift test sees them in pg_policies).
GRANT USAGE ON SCHEMA public TO quikticket_app;

-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'problem_counters', 'problem_records', 'problem_ticket_links',
        'incident_declarations', 'incident_comms'
    ]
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

-- +goose Down
ALTER TABLE kb_articles DROP COLUMN IF EXISTS kind;
DROP TABLE IF EXISTS incident_comms;
DROP TABLE IF EXISTS incident_declarations;
DROP TABLE IF EXISTS problem_ticket_links;
DROP TABLE IF EXISTS problem_records;
DROP TABLE IF EXISTS problem_counters;
