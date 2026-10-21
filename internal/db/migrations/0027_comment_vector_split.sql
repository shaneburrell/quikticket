-- +goose Up
-- Split ticket comment full-text vectors into public vs internal so a
-- requester searching ticket text can never probe confidential work notes.

ALTER TABLE tickets
    ADD COLUMN internal_comment_vector tsvector NOT NULL DEFAULT ''::tsvector;

CREATE INDEX tickets_internal_comment_vector_idx
    ON tickets USING gin (internal_comment_vector);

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
            WHERE c.ticket_id = ticket AND c.visibility = 'public'
        ),
        internal_comment_vector = (
            SELECT coalesce(
                       setweight(to_tsvector('simple', coalesce(string_agg(c.body, ' '), '')), 'C'),
                       ''::tsvector)
            FROM ticket_comments c
            WHERE c.ticket_id = ticket AND c.visibility = 'internal'
        )
    WHERE t.id = ticket;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Backfill existing tickets so public vs internal vectors are immediately accurate.
UPDATE tickets t
SET comment_vector = (
        SELECT coalesce(
                   setweight(to_tsvector('simple', coalesce(string_agg(c.body, ' '), '')), 'C'),
                   ''::tsvector)
        FROM ticket_comments c
        WHERE c.ticket_id = t.id AND c.visibility = 'public'
    ),
    internal_comment_vector = (
        SELECT coalesce(
                   setweight(to_tsvector('simple', coalesce(string_agg(c.body, ' '), '')), 'C'),
                   ''::tsvector)
        FROM ticket_comments c
        WHERE c.ticket_id = t.id AND c.visibility = 'internal'
    );

-- +goose Down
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

UPDATE tickets t
SET comment_vector = (
    SELECT coalesce(
               setweight(to_tsvector('simple', coalesce(string_agg(c.body, ' '), '')), 'C'),
               ''::tsvector)
    FROM ticket_comments c
    WHERE c.ticket_id = t.id
);

DROP INDEX IF EXISTS tickets_internal_comment_vector_idx;
ALTER TABLE tickets DROP COLUMN IF EXISTS internal_comment_vector;
