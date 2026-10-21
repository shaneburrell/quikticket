-- +goose Up
-- 0021: per-voter KB helpfulness (hardening wave, 2026-10-15).
--
-- The vote endpoint was a bare counter: one account could push helpful_yes
-- to any number (measured +5 with five identical clicks), and flipping a
-- yes to a no incremented BOTH columns. This table records one row per
-- (article, voter); the counters on kb_articles become a derived rollup and
-- the service moves a vote instead of double-counting it.
--
-- Pre-existing counter values stay: they are the (inflatable) history of
-- anonymous counting. From here every unit of the counter maps to a voter.

CREATE TABLE kb_votes (
    tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    article_id  uuid NOT NULL REFERENCES kb_articles(id) ON DELETE CASCADE,
    user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    helpful     boolean NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, article_id, user_id)
);

CREATE INDEX kb_votes_article_idx ON kb_votes (tenant_id, article_id);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['kb_votes']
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
    END LOOP;
END $$;
-- +goose StatementEnd

-- The app role needs explicit table grants (same pattern as 0015/0016);
-- without these the RLS suite fails closed with 42501 on the new table.
GRANT USAGE ON SCHEMA public TO quikticket_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON kb_votes TO quikticket_app;

-- +goose Down
DROP TABLE IF EXISTS kb_votes;
