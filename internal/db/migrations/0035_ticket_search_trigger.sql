-- +goose Up
-- The search vector only depends on title, description, number, and tags.
-- Firing the trigger on every UPDATE rewrote it for status and assignee
-- changes that cannot affect the vector. The function body is unchanged.

DROP TRIGGER IF EXISTS tickets_search_trigger ON tickets;
CREATE TRIGGER tickets_search_trigger
BEFORE INSERT OR UPDATE OF title, description, number, tags ON tickets
FOR EACH ROW EXECUTE FUNCTION refresh_ticket_search_vector();

-- +goose Down
DROP TRIGGER IF EXISTS tickets_search_trigger ON tickets;
CREATE TRIGGER tickets_search_trigger
BEFORE INSERT OR UPDATE ON tickets
FOR EACH ROW EXECUTE FUNCTION refresh_ticket_search_vector();
