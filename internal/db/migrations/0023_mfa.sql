-- +goose Up
-- 0023: password resets and authenticator secrets.
--
-- Both tables hang off the global users row. A reset is requested before any
-- tenant is chosen, and an authenticator belongs to the person rather than one
-- membership, so neither table has tenant_id and the tenant_isolation policy
-- does not apply. Lookup is by user id or an unguessable token hash.

CREATE TABLE password_resets (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id     uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash  text NOT NULL UNIQUE,
    expires_at  timestamptz NOT NULL,
    used_at     timestamptz,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX password_resets_user_idx ON password_resets (user_id);

CREATE TABLE auth_factors (
    user_id     uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret      text NOT NULL,
    enabled     boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);

GRANT SELECT, INSERT, UPDATE, DELETE ON password_resets TO quikticket_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON auth_factors TO quikticket_app;

-- +goose Down
DROP TABLE IF EXISTS auth_factors;
DROP TABLE IF EXISTS password_resets;
