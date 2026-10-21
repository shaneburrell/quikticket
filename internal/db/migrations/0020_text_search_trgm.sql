-- +goose Up
-- 0020: trigram indexes for the ILIKE search paths the Day-14 audit flagged
-- (scripts/perf_audit.sh Q12/Q13/Q15).
--
-- Two lessons from that audit are baked in here:
--
-- 1. citext has no gin_trgm_ops operator family: `citextcol ILIKE '%x%'` cannot
--    use a trigram index at all (the planner does not even build the bitmap
--    path). The queries cast to ::text (semantically identical under ILIKE),
--    so these indexes index the CAST expression and match the queries exactly.
--    internal/repo/cmdb.go SearchCIs carries the matching casts — the index
--    expressions and the SQL must move together.
--
-- 2. At demo scale (16k CIs = ~400 pages) the planner may STILL rationally
--    seq-scan a common search term; the index is for selective terms and for
--    growth, which is exactly when the seq-scan would stop being cheap.
--    docs/PERF.md records the measured crossover honestly.

CREATE INDEX configuration_items_name_trgm_idx
    ON configuration_items USING gin ((name::text) gin_trgm_ops);
CREATE INDEX configuration_items_description_trgm_idx
    ON configuration_items USING gin (description gin_trgm_ops);
CREATE INDEX configuration_items_sys_id_trgm_idx
    ON configuration_items USING gin ((coalesce(sys_id::text, '')) gin_trgm_ops);

CREATE INDEX assets_name_trgm_idx
    ON assets USING gin (name gin_trgm_ops);
CREATE INDEX assets_asset_tag_trgm_idx
    ON assets USING gin ((asset_tag::text) gin_trgm_ops);
CREATE INDEX assets_serial_number_trgm_idx
    ON assets USING gin (serial_number gin_trgm_ops);

CREATE INDEX changes_number_trgm_idx
    ON changes USING gin ((number::text) gin_trgm_ops);
CREATE INDEX changes_short_description_trgm_idx
    ON changes USING gin (short_description gin_trgm_ops);

CREATE INDEX kb_articles_title_trgm_idx
    ON kb_articles USING gin (title gin_trgm_ops);
CREATE INDEX problem_records_cause_trgm_idx
    ON problem_records USING gin (cause gin_trgm_ops);

-- +goose Down
DROP INDEX IF EXISTS problem_records_cause_trgm_idx;
DROP INDEX IF EXISTS kb_articles_title_trgm_idx;
DROP INDEX IF EXISTS changes_short_description_trgm_idx;
DROP INDEX IF EXISTS changes_number_trgm_idx;
DROP INDEX IF EXISTS assets_serial_number_trgm_idx;
DROP INDEX IF EXISTS assets_asset_tag_trgm_idx;
DROP INDEX IF EXISTS assets_name_trgm_idx;
DROP INDEX IF EXISTS configuration_items_sys_id_trgm_idx;
DROP INDEX IF EXISTS configuration_items_description_trgm_idx;
DROP INDEX IF EXISTS configuration_items_name_trgm_idx;
