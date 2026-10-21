-- +goose Up
ALTER TABLE tickets
    ADD COLUMN IF NOT EXISTS merged_into_id uuid REFERENCES tickets(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS tickets_merged_into_idx ON tickets (tenant_id, merged_into_id)
    WHERE merged_into_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS tickets_merged_into_idx;
ALTER TABLE tickets DROP COLUMN IF EXISTS merged_into_id;
