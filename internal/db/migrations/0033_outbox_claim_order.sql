-- +goose Up
-- Claim ordering is created_at, id so a retry (which pushes available_at
-- forward) cannot jump ahead of an older event that is also due. The
-- partial index matches that order. Dead-lettered rows are the ones whose
-- last_error the worker prefixes with 'dead:'.

CREATE INDEX outbox_events_pending_created_idx
    ON outbox_events (created_at, id)
    WHERE processed_at IS NULL;

CREATE INDEX outbox_events_processed_idx
    ON outbox_events (processed_at, id)
    WHERE processed_at IS NOT NULL;

CREATE INDEX outbox_events_dead_idx
    ON outbox_events (tenant_id, created_at, id)
    WHERE last_error LIKE 'dead:%';

-- +goose Down
DROP INDEX IF EXISTS outbox_events_dead_idx;
DROP INDEX IF EXISTS outbox_events_processed_idx;
DROP INDEX IF EXISTS outbox_events_pending_created_idx;
