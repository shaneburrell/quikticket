-- +goose Up
-- 0022: one pending approval request per entity.
--
-- Two submits could both observe "no open request" and insert a pending row.
-- Cancel the older duplicates (keep the newest per tenant + entity) so a dirty
-- database can take the unique index, then enforce it. approval_requests
-- already has RLS; this migration adds no table, policy, or grant.

WITH ranked AS (
    SELECT id,
           row_number() OVER (
               PARTITION BY tenant_id, entity_type, entity_id
               ORDER BY created_at DESC, id DESC
           ) AS rn
    FROM approval_requests
    WHERE state = 'pending'
)
UPDATE approval_requests AS ar
SET state = 'cancelled',
    decided_at = clock_timestamp()
FROM ranked
WHERE ar.id = ranked.id
  AND ranked.rn > 1;

CREATE UNIQUE INDEX approval_requests_one_pending_idx
    ON approval_requests (tenant_id, entity_type, entity_id)
    WHERE state = 'pending';

-- +goose Down
DROP INDEX IF EXISTS approval_requests_one_pending_idx;
