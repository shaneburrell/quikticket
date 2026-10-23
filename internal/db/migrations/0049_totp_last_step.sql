-- +goose Up
-- 0049: remember the last TOTP timestep accepted for a user so a code cannot
-- be replayed on a different API replica. The secret itself stays in `secret`;
-- application code envelope-encrypts it with a key derived from the session secret.

ALTER TABLE auth_factors
    ADD COLUMN IF NOT EXISTS last_step bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE auth_factors DROP COLUMN IF EXISTS last_step;
