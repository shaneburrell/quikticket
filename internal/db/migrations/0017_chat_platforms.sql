-- +goose Up
-- 0017: chat-platform webhooks (Slack / Teams stubs).
--
-- Chat integrations are webhook_endpoints with a rendering style: 'generic'
-- keeps the raw signed event JSON (machine consumers), 'slack' and 'msteams'
-- receive human text cards rendered from the same notification templates the
-- inbox uses. One store, one delivery queue, one retry policy — the platform
-- only changes the payload shape, so the delivery machinery (and its
-- at-least-once honesty) is not forked three ways.

ALTER TABLE webhook_endpoints ADD COLUMN platform text NOT NULL DEFAULT 'generic'
    CHECK (platform IN ('generic', 'slack', 'msteams'));

-- +goose Down
ALTER TABLE webhook_endpoints DROP COLUMN IF EXISTS platform;
