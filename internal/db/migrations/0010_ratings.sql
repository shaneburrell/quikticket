-- +goose Up

-- CSAT ratings (Day 10). One rating per user per ticket; re-rating replaces,
-- because the second impression after a fix-forward is the honest one. The
-- service layer enforces "requester (or admin) only"; this table just keeps
-- the promise structurally.
CREATE TABLE ticket_ratings (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ticket_id  uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    rater_id   uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    rater_name text NOT NULL DEFAULT '',
    score      smallint NOT NULL CHECK (score BETWEEN 1 AND 5),
    comment    text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (ticket_id, rater_id)
);

CREATE INDEX ticket_ratings_tenant_idx ON ticket_ratings (tenant_id, created_at);

-- +goose Down

DROP TABLE ticket_ratings;
