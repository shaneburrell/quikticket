-- +goose Up
-- notifications.ticket_id lied: fan-out from changes and catalog orders lands
-- the same column (fanoutChange/fanoutCatalog pass their entity ids), and the
-- REFERENCES tickets(id) FK dead-lettered every one of those events. The
-- Day-12 coverage push ran the fan-outs for the first time and hit exactly
-- that wall. The column has always been a generic entity pointer — name it
-- that and drop the constraint; `link` carries the human route, and consumers
-- treat the id as opaque.
ALTER TABLE notifications DROP CONSTRAINT notifications_ticket_id_fkey;
ALTER TABLE notifications RENAME COLUMN ticket_id TO entity_id;
COMMENT ON COLUMN notifications.entity_id IS
    'Row the notification points at: ticket, change, or catalog order. Deliberately unconstrained — every domain fans out here.';

-- +goose Down
-- Rolling back means the old FK contract again: only real ticket ids may
-- survive. Non-ticket notifications were a data category the old schema never
-- supported, so the down honestly removes them rather than stranding rows
-- that would violate the re-added constraint.
DELETE FROM notifications
 WHERE entity_id IS NOT NULL
   AND entity_id NOT IN (SELECT id FROM tickets);
ALTER TABLE notifications RENAME COLUMN entity_id TO ticket_id;
ALTER TABLE notifications
    ADD CONSTRAINT notifications_ticket_id_fkey
    FOREIGN KEY (ticket_id) REFERENCES tickets(id) ON DELETE CASCADE;
