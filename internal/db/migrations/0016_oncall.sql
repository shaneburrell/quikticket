-- +goose Up
-- 0016: on-call scheduling.
--
-- Concrete dated shifts per group. The routing engine's on_call strategy now
-- prefers a covering shift (kind='override' beats 'schedule') and only falls
-- back to the v1 groups.on_call rotation arithmetic. Shifts are real UTC
-- intervals; the weekly generator in the UI expands a weekday+start+duration
-- template into N concrete rows so DST is the scheduler's problem at write
-- time, not the resolver's at read time.

CREATE TABLE on_call_shifts (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    tenant_id  uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    group_id   uuid NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    starts_at  timestamptz NOT NULL,
    ends_at    timestamptz NOT NULL,
    kind       text NOT NULL DEFAULT 'schedule' CHECK (kind IN ('schedule', 'override')),
    note       text NOT NULL DEFAULT '',
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (ends_at > starts_at)
);

CREATE INDEX on_call_shifts_window_idx ON on_call_shifts (tenant_id, group_id, starts_at);
CREATE INDEX on_call_shifts_user_idx ON on_call_shifts (tenant_id, user_id);

-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['on_call_shifts']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
        EXECUTE format($fmt$
            CREATE POLICY tenant_isolation ON %I
                AS PERMISSIVE FOR ALL TO PUBLIC
                USING (
                    CASE
                        WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN TRUE
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
                WITH CHECK (
                    CASE
                        WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL THEN TRUE
                        ELSE tenant_id = current_setting('app.tenant_id', true)::uuid
                    END
                )
        $fmt$, t);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO quikticket_app', t);
    END LOOP;
END
$$
-- +goose StatementEnd

-- +goose Down
DROP TABLE IF EXISTS on_call_shifts;
