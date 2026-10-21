-- Identity and authorization: roles, permissions, sessions, API tokens, invites and
-- an authentication audit trail. Membership roles resolve to permissions in code
-- (internal/authz) so new permissions do not need a migration.
-- +goose Up

-- Named roles per tenant. is_builtin roles ship with quikticket and cannot be deleted;
-- tenants may add custom roles by choosing a permission set.
CREATE TABLE roles (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name            text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{1,39}$'),
    description     text NOT NULL DEFAULT '',
    is_builtin      boolean NOT NULL DEFAULT false,
    -- Explicit allow-list of permissions. Empty means "use the built-in default set".
    permissions     text[] NOT NULL DEFAULT '{}',
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, name)
);

-- Server-side sessions. Only the sha256 of the cookie token is stored.
CREATE TABLE sessions (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id         uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash      text NOT NULL UNIQUE,
    user_agent      text NOT NULL DEFAULT '',
    ip              text NOT NULL DEFAULT '',
    csrf_hash       text NOT NULL DEFAULT '',
    expires_at      timestamptz NOT NULL,
    last_seen_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
    revoked_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX sessions_tenant_idx ON sessions (tenant_id, expires_at DESC);
CREATE INDEX sessions_user_idx ON sessions (user_id);

-- Bearer tokens for REST and MCP. Scopes are permission names; an empty list means the
-- token inherits the holder's role exactly.
CREATE TABLE api_tokens (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id         uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name            text NOT NULL,
    token_hash      text NOT NULL UNIQUE,
    token_prefix    text NOT NULL,
    scopes          text[] NOT NULL DEFAULT '{}',
    last_used_at    timestamptz,
    expires_at      timestamptz,
    revoked_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, user_id, name)
);

CREATE INDEX api_tokens_tenant_idx ON api_tokens (tenant_id);

-- One-time invites and password resets share a token table.
CREATE TABLE invites (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    email           citext NOT NULL,
    role            text NOT NULL DEFAULT 'requester',
    token_hash      text NOT NULL UNIQUE,
    invited_by      uuid REFERENCES users(id) ON DELETE SET NULL,
    accepted_at     timestamptz,
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX invites_tenant_email_idx ON invites (tenant_id, email);

-- Failed logins per identity, used for lockout. Keyed by tenant+email so one noisy
-- tenant cannot lock users out of another tenant.
CREATE TABLE auth_attempts (
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    email           citext NOT NULL,
    failures        integer NOT NULL DEFAULT 0,
    locked_until    timestamptz,
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, email)
);

-- Append-only record of authentication events (login, logout, failure, token issued).
CREATE TABLE auth_audit (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id       uuid REFERENCES tenants(id) ON DELETE CASCADE,
    user_id         uuid REFERENCES users(id) ON DELETE SET NULL,
    email           text NOT NULL DEFAULT '',
    action          text NOT NULL,
    outcome         text NOT NULL,
    via             text NOT NULL DEFAULT '',
    ip              text NOT NULL DEFAULT '',
    user_agent      text NOT NULL DEFAULT '',
    detail          jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX auth_audit_tenant_time_idx ON auth_audit (tenant_id, created_at DESC);

-- Default role rows for every existing tenant.
INSERT INTO roles (tenant_id, name, description, is_builtin)
SELECT t.id, r.name, r.description, true
FROM tenants t
CROSS JOIN (VALUES
    ('admin',     'Full control of the tenant'),
    ('manager',   'Agents plus reporting, SLA and workflow configuration'),
    ('agent',     'Work queues, tickets, CI and knowledge'),
    ('requester', 'Raise and follow up on their own requests'),
    ('readonly',  'Read everything, change nothing')
) AS r(name, description)
ON CONFLICT (tenant_id, name) DO NOTHING;

-- Redefine the trigger installer so it is idempotent, then attach updated_at triggers
-- to the tables added by this migration.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION install_updated_at()
RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    t record;
BEGIN
    FOR t IN
        SELECT table_name FROM information_schema.columns
        WHERE table_schema = 'public' AND column_name = 'updated_at'
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS set_updated_at ON public.%I', t.table_name);
        EXECUTE format(
            'CREATE TRIGGER set_updated_at BEFORE UPDATE ON public.%I
             FOR EACH ROW EXECUTE FUNCTION set_updated_at()', t.table_name);
    END LOOP;
END;
$$;
-- +goose StatementEnd

SELECT install_updated_at();

-- +goose Down
DROP TABLE IF EXISTS auth_audit;
DROP TABLE IF EXISTS auth_attempts;
DROP TABLE IF EXISTS invites;
DROP TABLE IF EXISTS api_tokens;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS roles;
