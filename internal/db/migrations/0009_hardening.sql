-- +goose Up

-- Idempotency-Key store (Day 9 hardening). A POST carrying an Idempotency-Key
-- claims a row before running; the completed response is stored so a retry of
-- the same request replays the first answer instead of double-firing. Scope is
-- (tenant, actor, method, path, key): a key is only meaningful to the caller
-- that minted it, on the endpoint it was minted for.
CREATE TABLE idempotency_keys (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id    uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    actor_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    method       text   NOT NULL,
    path         text   NOT NULL,
    key          text   NOT NULL,
    -- 0 means "claimed, still running"; any HTTP status means completed.
    status       int    NOT NULL DEFAULT 0,
    response_body text  NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    UNIQUE (tenant_id, actor_id, method, path, key)
);
CREATE INDEX idempotency_keys_created_idx ON idempotency_keys (created_at);

-- MCP tool-call audit (Day 9): one row per tools/call with the resolved
-- identity, whether the call errored, and how long it took. Written
-- best-effort from the MCP deps.caller choke point — an audit insert must
-- never fail the call it is auditing, so failures only log.
CREATE TABLE mcp_tool_calls (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid REFERENCES tenants(id) ON DELETE CASCADE,
    actor_id   uuid,
    actor_name text NOT NULL DEFAULT '',
    tool       text NOT NULL,
    ok         boolean NOT NULL,
    duration_ms bigint NOT NULL DEFAULT 0,
    detail     text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX mcp_tool_calls_tenant_time_idx ON mcp_tool_calls (tenant_id, created_at);

-- +goose Down
DROP TABLE IF EXISTS mcp_tool_calls;
DROP TABLE IF EXISTS idempotency_keys;
