package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// HardeningRoutes: Idempotency-Key claims and the MCP tool-call audit.
type HardeningRoutes struct{ Q db.Querier }

// NewHardening builds the store for Day-9 hardening tables.
func NewHardening(q db.Querier) *HardeningRoutes { return &HardeningRoutes{Q: q} }

// ErrKeyInProgress means a matching Idempotency-Key is claimed but its first
// request has not completed yet.
var ErrKeyInProgress = errors.New("idempotency: request in progress")

// ErrIdempotencyMismatch means the Idempotency-Key was already used for a
// different request payload (query string and body) on the same path.
var ErrIdempotencyMismatch = errors.New("idempotency: key reused with a different request")

// idempotencyFPPrefix marks a stored request fingerprint at the head of
// idempotency_keys.response_body: "fp1:" + 64 hex chars (SHA-256) + the
// response body. Rows written before fingerprints existed have no marker and
// are replayed as plain bodies. Keeping the fingerprint in the existing column
// avoids a schema change for what is short-lived middleware plumbing.
const (
	idempotencyFPPrefix = "fp1:"
	idempotencyFPLen    = len(idempotencyFPPrefix) + 64
)

// splitFingerprint separates the stored fingerprint from the stored body.
func splitFingerprint(stored string) (fp, body string) {
	if len(stored) >= idempotencyFPLen && stored[:len(idempotencyFPPrefix)] == idempotencyFPPrefix {
		return stored[len(idempotencyFPPrefix):idempotencyFPLen], stored[idempotencyFPLen:]
	}
	return "", stored
}

// IdempotencyClaim is a replayable stored response.
type IdempotencyClaim struct {
	ID         string
	Replay     bool // true: the response below is the completed first answer
	Status     int
	Body       string
	Completing bool // true when this call owns the claim and must complete it
}

// IdempotencyClaim atomically takes ownership of (tenant, actor, method, path,
// key). Either the caller claims a fresh slot (Completing=true), receives the
// stored response of the first attempt (Replay=true), learns the first
// attempt is still running (ErrKeyInProgress), or learns the key was first
// used with a different payload (ErrIdempotencyMismatch). fingerprint is a
// SHA-256 hex digest of the request's query string and body.
func (r *HardeningRoutes) IdempotencyClaim(ctx context.Context, tenantID, actorID, method, path, key, fingerprint string) (IdempotencyClaim, error) {
	var c IdempotencyClaim
	err := r.Q.QueryRow(ctx, `
		INSERT INTO idempotency_keys (tenant_id, actor_id, method, path, key, response_body)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, actor_id, method, path, key) DO NOTHING
		RETURNING id::text`,
		tenantID, actorID, method, path, key, idempotencyFPPrefix+fingerprint).Scan(&c.ID)
	if err == nil {
		c.Completing = true
		return c, nil
	}
	if !db.IsNotFound(err) {
		return c, err
	}
	var status int
	var stored string
	if err := r.Q.QueryRow(ctx, `
		SELECT status, response_body FROM idempotency_keys
		WHERE tenant_id = $1 AND actor_id = $2 AND method = $3 AND path = $4 AND key = $5`,
		tenantID, actorID, method, path, key).Scan(&status, &stored); err != nil {
		return c, err
	}
	storedFP, body := splitFingerprint(stored)
	if storedFP != "" && storedFP != fingerprint {
		return c, ErrIdempotencyMismatch
	}
	if status == 0 {
		return c, ErrKeyInProgress
	}
	c.Status, c.Body, c.Replay = status, body, true
	return c, nil
}

// IdempotencyComplete stores the response for a claimed request. Bodies are
// capped by the caller (the middleware keeps ≤64 KiB responses). The request
// fingerprint written at claim time is preserved ahead of the body.
func (r *HardeningRoutes) IdempotencyComplete(ctx context.Context, claimID string, status int, body string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE idempotency_keys
		SET status = $2,
		    response_body = CASE WHEN response_body LIKE 'fp1:%' THEN left(response_body, 68) ELSE '' END || $3,
		    completed_at = clock_timestamp()
		WHERE id::text = $1 AND status = 0`, claimID, status, body)
	return err
}

// IdempotencyRelease drops a claim whose request died before answering (panic,
// shutdown) so a retry can try again instead of sticking on "in progress".
func (r *HardeningRoutes) IdempotencyRelease(ctx context.Context, claimID string) error {
	_, err := r.Q.Exec(ctx, `DELETE FROM idempotency_keys WHERE id::text = $1 AND status = 0`, claimID)
	return err
}

// IdempotencyPrune removes keys older than the retention window. Completed
// keys age from completed_at. In-progress claims (status 0) age from
// created_at so a crash cannot pin a key forever. Deletes run in batches.
func (r *HardeningRoutes) IdempotencyPrune(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	interval := fmt.Sprintf("%d milliseconds", olderThan.Milliseconds())
	const batch = 1000
	var total int
	for {
		if err := ctx.Err(); err != nil {
			if total > 0 {
				return total, nil
			}
			return total, err
		}
		tag, err := r.Q.Exec(ctx, `
			DELETE FROM idempotency_keys
			WHERE id IN (
				SELECT id FROM idempotency_keys
				WHERE (status <> 0 AND completed_at IS NOT NULL AND completed_at < clock_timestamp() - $1::interval)
				   OR (status = 0 AND created_at < clock_timestamp() - $1::interval)
				ORDER BY created_at, id
				LIMIT $2
			)`, interval, batch)
		if err != nil {
			if total > 0 && ctx.Err() != nil {
				return total, nil
			}
			return total, err
		}
		n := int(tag.RowsAffected())
		total += n
		if n == 0 || n < batch {
			return total, nil
		}
	}
}

// MCPAuditInsert records one MCP tool call. tenant_id may be empty (anonymous).
func (r *HardeningRoutes) MCPAuditInsert(ctx context.Context, tenantID, actorID, actorName, tool string, ok bool, ms int64, detail string) error {
	var t, a any
	if tenantID != "" {
		t = tenantID
	}
	if actorID != "" {
		a = actorID
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO mcp_tool_calls (tenant_id, actor_id, actor_name, tool, ok, duration_ms, detail)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, left($7, 500))`,
		t, a, actorName, tool, ok, ms, detail)
	return err
}
