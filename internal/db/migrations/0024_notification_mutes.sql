-- +goose Up
-- 0024: per-user muted notification kinds.
--
-- An empty array mutes nothing. Fan-out skips the inbox row and the email
-- for a listed kind; outbound webhooks are not affected.

ALTER TABLE notification_prefs
    ADD COLUMN muted_kinds jsonb NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE notification_prefs DROP COLUMN muted_kinds;
