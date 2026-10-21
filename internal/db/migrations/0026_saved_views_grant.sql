-- +goose Up
-- Databases that already applied 0025 before the app role was granted never
-- re-run that file. This step grants the same privileges again. GRANT is
-- idempotent, so a fresh database that already ran the 0025 grant is unchanged.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quikticket_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON saved_views TO quikticket_app;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- 0025 also grants these privileges on a fresh install. Revoking them here
-- would take the table away from quikticket_app while the table still exists.
SELECT 1;
