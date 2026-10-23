-- +goose Up
-- Failing SLA escalations must leave the timer running without occupying every
-- worker batch. fail_attempts / next_attempt_at push a poison timer out of
-- claimDueTimers until the backoff elapses. outbox_events_created_idx serves
-- the stats probe `ORDER BY created_at DESC LIMIT 1`.

ALTER TABLE sla_timers
    ADD COLUMN fail_attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN next_attempt_at timestamptz;

CREATE INDEX sla_timers_next_attempt_idx
    ON sla_timers (next_attempt_at)
    WHERE state = 'running' AND next_attempt_at IS NOT NULL;

CREATE INDEX outbox_events_created_idx ON outbox_events (created_at DESC);

-- +goose Down
DROP INDEX IF EXISTS outbox_events_created_idx;
DROP INDEX IF EXISTS sla_timers_next_attempt_idx;
ALTER TABLE sla_timers
    DROP COLUMN IF EXISTS next_attempt_at,
    DROP COLUMN IF EXISTS fail_attempts;
