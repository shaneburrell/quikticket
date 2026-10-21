-- Base schema: extensions, shared trigger machinery and the tenant/user spine that
-- every later module hangs off.
-- +goose Up
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS citext;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION set_updated_at()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Tenants are the top of the isolation hierarchy. slug is stable and URL-safe.
CREATE TABLE tenants (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    slug            text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,30}$'),
    name            text NOT NULL,
    locale          text NOT NULL DEFAULT 'en-US',
    timezone        text NOT NULL DEFAULT 'UTC',
    ticket_prefix   text NOT NULL DEFAULT 'TKT',
    settings        jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- Users are global so one identity can hold memberships in several tenants.
CREATE TABLE users (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    email           citext NOT NULL UNIQUE,
    password_hash   text NOT NULL DEFAULT '',
    display_name    text NOT NULL,
    title           text NOT NULL DEFAULT '',
    phone           text NOT NULL DEFAULT '',
    locale          text NOT NULL DEFAULT 'en-US',
    timezone        text NOT NULL DEFAULT 'UTC',
    avatar_url      text NOT NULL DEFAULT '',
    is_active       boolean NOT NULL DEFAULT true,
    is_service_account boolean NOT NULL DEFAULT false,
    last_login_at   timestamptz,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- Membership joins a user to a tenant with a role name resolved in authz (Day 2).
CREATE TABLE memberships (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id       uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id         uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role            text NOT NULL DEFAULT 'requester',
    is_active       boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (tenant_id, user_id)
);

CREATE INDEX memberships_user_idx ON memberships (user_id);

-- app_meta stores one-time bootstrap facts (seed marker, schema feature flags).
CREATE TABLE app_meta (
    key         text PRIMARY KEY,
    value       jsonb NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT clock_timestamp()
);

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
        EXECUTE format(
            'CREATE TRIGGER set_updated_at BEFORE UPDATE ON public.%I
             FOR EACH ROW EXECUTE FUNCTION set_updated_at()', t.table_name);
    END LOOP;
END;
$$;
-- +goose StatementEnd

SELECT install_updated_at();

-- +goose Down
DROP FUNCTION IF EXISTS install_updated_at() CASCADE;
DROP TABLE IF EXISTS app_meta;
DROP TABLE IF EXISTS memberships;
DROP TABLE IF EXISTS users;
DROP TABLE IF EXISTS tenants;
DROP FUNCTION IF EXISTS set_updated_at() CASCADE;
DROP EXTENSION IF EXISTS pg_trgm;
DROP EXTENSION IF EXISTS citext;
DROP EXTENSION IF EXISTS vector;
