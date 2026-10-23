package repo

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/db"
)

// AuditRoutes is the append-only, hash-chained audit trail store. The chain
// is per tenant: every row's row_hash covers its payload plus the previous
// row's hash, and audit_chain holds the head under a row lock so appends
// serialize without locking the log itself.
type AuditRoutes struct{ Q db.Querier }

// NewAudit builds the audit store.
func NewAudit(q db.Querier) *AuditRoutes { return &AuditRoutes{Q: q} }

// AuditEntry is one row of the trail.
type AuditEntry struct {
	ID         string          `json:"id"`
	ActorID    string          `json:"actor_id,omitempty"`
	ActorName  string          `json:"actor_name"`
	Action     string          `json:"action"`
	Entity     string          `json:"entity"`
	EntityID   string          `json:"entity_id"`
	Summary    string          `json:"summary"`
	Detail     json.RawMessage `json:"detail"`
	OccurredAt time.Time       `json:"occurred_at"`
	Seq        int64           `json:"seq"`
	PrevHash   string          `json:"prev_hash,omitempty"`
	RowHash    string          `json:"row_hash"`
}

// ErrNoAuditAnchor means the tenant never had a retention purge, so the
// chain is expected to start from a true genesis (prev_hash NULL).
var ErrNoAuditAnchor = errors.New("repo: audit chain has no purge anchor")

// CanonicalJSON re-marshals jsonb through Go's encoder so the bytes that get
// hashed survive Postgres' jsonb normalization (sorted keys, no spaces).
// Anything that stores or re-hashes a detail payload must pass through here.
func CanonicalJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// AuditHash is the chain function: sha256 over fixed-order fields, the
// previous hash (32 zero bytes for an anchor) and the sequence number.
// Every string is length-prefixed so "ab|c" and "a|bc" cannot collide.
func AuditHash(prev []byte, seq int64, tenantID, actorID, actorName, action, entity, entityID, summary string, detail []byte, at time.Time) []byte {
	h := sha256.New()
	write := func(s string) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		h.Write(l[:])
		h.Write([]byte(s))
	}
	var p [32]byte
	if len(prev) == 32 {
		copy(p[:], prev)
	}
	h.Write(p[:])
	var s [8]byte
	binary.BigEndian.PutUint64(s[:], uint64(seq))
	h.Write(s[:])
	write(tenantID)
	write(actorID)
	write(actorName)
	write(action)
	write(entity)
	write(entityID)
	write(summary)
	write(string(detail))
	var t [8]byte
	// Postgres timestamptz keeps microseconds; hashing nanoseconds would make
	// the verifier recompute a different digest from the row it read back.
	binary.BigEndian.PutUint64(t[:], uint64(at.UTC().Truncate(time.Microsecond).UnixNano()))
	h.Write(t[:])
	return h.Sum(nil)
}

var zeroHash = make([]byte, 32)

// AuditAppend locks the tenant's chain head, computes the next row's hash,
// inserts the row, and advances the head. It runs inside the caller's
// transaction (RunInTenantTx binding), so audit rows commit or roll back
// with the action they describe — no audit row for a mutation that failed.
func (r *AuditRoutes) AuditAppend(ctx context.Context, tenantID string, actorID, actorName, action, entity, entityID, summary string, detail []byte, at time.Time) (AuditEntry, error) {
	var out AuditEntry
	detail = CanonicalJSON(detail)

	// Ensure the head row exists, then take the lock. seq 0 with the all-zero
	// sentinel means "chain empty" — the first real append gets seq 1 and a
	// NULL prev_hash.
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO audit_chain (tenant_id, last_hash, seq)
		VALUES ($1, decode('0000000000000000000000000000000000000000000000000000000000000000','hex'), 0)
		ON CONFLICT (tenant_id) DO NOTHING`, tenantID); err != nil {
		return out, err
	}
	var prev []byte
	var seq int64
	if err := r.Q.QueryRow(ctx,
		`SELECT last_hash, seq FROM audit_chain WHERE tenant_id = $1 FOR UPDATE`, tenantID).
		Scan(&prev, &seq); err != nil {
		return out, err
	}
	first := seq == 0
	seq++

	rowHash := AuditHash(prev, seq, tenantID, actorID, actorName, action, entity, entityID, summary, detail, at)
	var prevCol any
	if !first {
		prevCol = prev
	}

	var prevRaw, hashRaw []byte
	err := r.Q.QueryRow(ctx, `
		INSERT INTO audit_log (tenant_id, actor_id, actor_name, action, entity, entity_id, summary, detail,
		                       occurred_at, prev_hash, row_hash, seq)
		VALUES ($1, NULLIF($2,'')::uuid, $3, $4, $5, $6, $7, $8::jsonb,
		        $9, $10, $11, $12)
		RETURNING id::text, actor_name, COALESCE(actor_id::text,''), occurred_at, seq,
		          COALESCE(prev_hash, ''::bytea), row_hash`,
		tenantID, actorID, actorName, action, entity, entityID, summary, detail,
		at, prevCol, rowHash, seq).
		Scan(&out.ID, &out.ActorName, &out.ActorID, &out.OccurredAt, &out.Seq, &prevRaw, &hashRaw)
	if err != nil {
		return out, err
	}
	out.Detail = detail
	out.ActorID = actorID
	out.PrevHash = hex.EncodeToString(prevRaw)
	out.RowHash = hex.EncodeToString(hashRaw)

	_, err = r.Q.Exec(ctx, `
		UPDATE audit_chain SET last_hash = $2, seq = $3, updated_at = clock_timestamp() WHERE tenant_id = $1`,
		tenantID, rowHash, seq)
	return out, err
}

// AuditFilter narrows AuditList.
type AuditFilter struct {
	ActorID  string
	Entity   string
	EntityID string
	Action   string
	From     *time.Time
	To       *time.Time
	Limit    int
	// Cursor is "occurred_atRFC3339Nano|id" of the last row of the last page.
	Cursor string
}

func (f AuditFilter) where(tenantID string) (string, []any) {
	where := []string{"tenant_id = $1::uuid"}
	args := []any{tenantID}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.ActorID != "" {
		add("actor_id = $%d::uuid", f.ActorID)
	}
	if f.Entity != "" {
		add("entity = $%d", f.Entity)
	}
	if f.EntityID != "" {
		add("entity_id = $%d", f.EntityID)
	}
	if f.Action != "" {
		add("action = $%d", f.Action)
	}
	if f.From != nil {
		add("occurred_at >= $%d", *f.From)
	}
	if f.To != nil {
		add("occurred_at <= $%d", *f.To)
	}
	return strings.Join(where, " AND "), args
}

const auditCols = `SELECT id::text, COALESCE(actor_id::text,''), actor_name, action, entity, entity_id, summary,
	                  detail, occurred_at, seq, COALESCE(prev_hash, ''::bytea), row_hash
	           FROM audit_log`

func scanAuditRows(rows pgx.Rows, limit int) ([]AuditEntry, string) {
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var detail, prev, hash []byte
		if err := rows.Scan(&e.ID, &e.ActorID, &e.ActorName, &e.Action, &e.Entity, &e.EntityID,
			&e.Summary, &detail, &e.OccurredAt, &e.Seq, &prev, &hash); err != nil {
			return out, ""
		}
		e.Detail = CanonicalJSON(detail)
		e.PrevHash = hex.EncodeToString(prev)
		e.RowHash = hex.EncodeToString(hash)
		out = append(out, e)
	}
	next := ""
	if len(out) == limit {
		last := out[len(out)-1]
		next = last.OccurredAt.Format(time.RFC3339Nano) + "|" + last.ID
	}
	return out, next
}

// AuditList pages the trail newest-first with keyset pagination.
func (r *AuditRoutes) AuditList(ctx context.Context, tenantID string, f AuditFilter) ([]AuditEntry, string, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	where, args := f.where(tenantID)
	if f.Cursor != "" {
		parts := strings.SplitN(f.Cursor, "|", 2)
		if len(parts) != 2 {
			return nil, "", fmt.Errorf("repo: bad audit cursor %q", f.Cursor)
		}
		args = append(args, parts[0], parts[1])
		q := auditCols + fmt.Sprintf(" WHERE %s AND (occurred_at, id) < ($%d::timestamptz, $%d::uuid)",
			where, len(args)-1, len(args)) +
			fmt.Sprintf(" ORDER BY occurred_at DESC, id DESC LIMIT %d", limit)
		rows, err := r.Q.Query(ctx, q, args...)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		out, next := scanAuditRows(rows, limit)
		return out, next, nil
	}
	q := auditCols + " WHERE " + where + fmt.Sprintf(" ORDER BY occurred_at DESC, id DESC LIMIT %d", limit)
	rows, err := r.Q.Query(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out, next := scanAuditRows(rows, limit)
	return out, next, nil
}

// AuditChainRow is the minimal shape the verifier recomputes hashes from.
type AuditChainRow struct {
	ID         string
	ActorID    string
	ActorName  string
	Action     string
	Entity     string
	EntityID   string
	Summary    string
	Detail     []byte
	OccurredAt time.Time
	Seq        int64
	PrevHash   []byte
	RowHash    []byte
}

// AuditChainPages streams the tenant's chain in ascending seq order.
func (r *AuditRoutes) AuditChainPages(ctx context.Context, tenantID string, afterSeq int64, limit int) ([]AuditChainRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, COALESCE(actor_id::text,''), actor_name, action, entity, entity_id, summary,
		       detail, occurred_at, seq, COALESCE(prev_hash, ''::bytea), row_hash
		FROM audit_log WHERE tenant_id = $1::uuid AND seq > $2
		ORDER BY seq LIMIT $3`, tenantID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditChainRow
	for rows.Next() {
		var c AuditChainRow
		if err := rows.Scan(&c.ID, &c.ActorID, &c.ActorName, &c.Action, &c.Entity, &c.EntityID,
			&c.Summary, &c.Detail, &c.OccurredAt, &c.Seq, &c.PrevHash, &c.RowHash); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// AuditChainState returns the chain head (hash plus issued sequence length)
// and how many rows retention has removed. The verifier reconciles against
// this: survivors + purged must equal the head's seq, and the newest
// survivor must be the head row, or history was removed off the books.
func (r *AuditRoutes) AuditChainState(ctx context.Context, tenantID string) (headHash []byte, headSeq int64, purgedTotal int64, err error) {
	err = r.Q.QueryRow(ctx,
		`SELECT last_hash, seq FROM audit_chain WHERE tenant_id = $1::uuid`, tenantID).
		Scan(&headHash, &headSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		headHash, headSeq, err = nil, 0, nil
	} else if err != nil {
		return nil, 0, 0, err
	}
	err = r.Q.QueryRow(ctx,
		`SELECT COALESCE(sum(purged_rows), 0) FROM audit_purges WHERE tenant_id = $1::uuid`, tenantID).
		Scan(&purgedTotal)
	if errors.Is(err, pgx.ErrNoRows) {
		purgedTotal, err = 0, nil
	}
	return headHash, headSeq, purgedTotal, err
}

// AuditAnchor reports the newest intentional truncation: the hash of the
// last row removed by retention, and its cutoff.
func (r *AuditRoutes) AuditAnchor(ctx context.Context, tenantID string) (lastDeletedHash []byte, purgedBefore time.Time, err error) {
	err = r.Q.QueryRow(ctx, `
		SELECT last_deleted_hash, purged_before FROM audit_purges
		WHERE tenant_id = $1::uuid ORDER BY purged_before DESC LIMIT 1`, tenantID).
		Scan(&lastDeletedHash, &purgedBefore)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, ErrNoAuditAnchor
	}
	return lastDeletedHash, purgedBefore, err
}

// auditPurgeBatch bounds one DELETE. The whole purge still commits in the
// caller's transaction so the receipt matches the rows that vanished.
const auditPurgeBatch = 500

// AuditPurgeBefore is the retention executor. The anchor is the highest seq
// strictly below the first row still inside the retention window (or the
// highest seq at all, when every row is old). Deletes are `seq <= anchor`,
// in batches, never `occurred_at < cutoff`: seq is the chain order, and a
// clock-skewed occurred_at must not punch a hole in the middle of it.
// Must run inside a transaction (RunInTenantTx) so the immutability trigger
// sees app.audit_purge and the receipt commits with the deletes.
func (r *AuditRoutes) AuditPurgeBefore(ctx context.Context, tenantID string, cutoff time.Time) (int64, error) {
	var boundary *int64
	if err := r.Q.QueryRow(ctx, `
		SELECT min(seq) FROM audit_log
		WHERE tenant_id = $1::uuid AND occurred_at >= $2`, tenantID, cutoff).Scan(&boundary); err != nil {
		return 0, err
	}

	var anchorSeq int64
	var hash []byte
	var err error
	if boundary == nil {
		err = r.Q.QueryRow(ctx, `
			SELECT seq, row_hash FROM audit_log
			WHERE tenant_id = $1::uuid
			ORDER BY seq DESC
			LIMIT 1`, tenantID).Scan(&anchorSeq, &hash)
	} else {
		err = r.Q.QueryRow(ctx, `
			SELECT seq, row_hash FROM audit_log
			WHERE tenant_id = $1::uuid AND seq < $2
			ORDER BY seq DESC
			LIMIT 1`, tenantID, *boundary).Scan(&anchorSeq, &hash)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	if _, err := r.Q.Exec(ctx, `SET LOCAL app.audit_purge = 'on'`); err != nil {
		return 0, err
	}
	var total int64
	for {
		tag, err := r.Q.Exec(ctx, `
			DELETE FROM audit_log
			WHERE id IN (
				SELECT id FROM audit_log
				WHERE tenant_id = $1::uuid AND seq <= $2
				ORDER BY seq
				LIMIT $3
			)`, tenantID, anchorSeq, auditPurgeBatch)
		if err != nil {
			return total, err
		}
		n := tag.RowsAffected()
		total += n
		if n == 0 || n < auditPurgeBatch {
			break
		}
	}
	if total == 0 {
		return 0, nil
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO audit_purges (tenant_id, purged_before, purged_rows, last_deleted_hash)
		VALUES ($1, $2, $3, $4)`, tenantID, cutoff, total, hash); err != nil {
		return 0, err
	}
	return total, nil
}

// AuditTenantsWithTrail lists tenants that have a chain to purge (worker).
func (r *AuditRoutes) AuditTenantsWithTrail(ctx context.Context) ([]string, error) {
	rows, err := r.Q.Query(ctx, `SELECT tenant_id::text FROM audit_chain ORDER BY tenant_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
