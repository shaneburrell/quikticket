-- +goose Up
-- Foreign keys that delete a user (or check the reference) without an index
-- on the referencing column seq-scan the child table. Leading tenant_id
-- matches the rest of the ticket indexes; the partial predicate skips the
-- many nulls these columns allow.

CREATE INDEX tickets_opened_by_idx ON tickets (tenant_id, opened_by) WHERE opened_by IS NOT NULL;
CREATE INDEX tickets_resolved_by_idx ON tickets (tenant_id, resolved_by) WHERE resolved_by IS NOT NULL;
CREATE INDEX tickets_closed_by_idx ON tickets (tenant_id, closed_by) WHERE closed_by IS NOT NULL;
CREATE INDEX ticket_comments_author_idx ON ticket_comments (tenant_id, author_id) WHERE author_id IS NOT NULL;
CREATE INDEX ticket_activities_actor_idx ON ticket_activities (tenant_id, actor_id) WHERE actor_id IS NOT NULL;
CREATE INDEX notification_deliveries_user_idx ON notification_deliveries (tenant_id, user_id) WHERE user_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS notification_deliveries_user_idx;
DROP INDEX IF EXISTS ticket_activities_actor_idx;
DROP INDEX IF EXISTS ticket_comments_author_idx;
DROP INDEX IF EXISTS tickets_closed_by_idx;
DROP INDEX IF EXISTS tickets_resolved_by_idx;
DROP INDEX IF EXISTS tickets_opened_by_idx;
