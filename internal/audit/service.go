// Package audit is the tamper-evident governance trail. Every recorded
// action appends to a per-tenant hash chain: row N's hash covers its payload
// plus row N-1's hash, so editing or removing history breaks the chain, and
// /audit/verify proves it. Retention is explicit history *compression*, not
// deletion: the purge job records the hash of the newest row it removed as
// the chain's new anchor, and the verifier honors that anchor.
//
// Everything here runs behind audit:read (managers and up). Writes go through
// other services (ticket transitions, token revocations, SLA config, webhook
// changes) inside their own tenant transaction, so an audit row commits or
// vanishes together with the action it describes.
package audit

import (
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service is the audit facade used by the other domains and the API layer.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	clock  func() time.Time
}

// New wires the service the same way every domain service is wired.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, clock: time.Now}
}

// WithClock swaps the clock (tests).
func (s *Service) WithClock(f func() time.Time) *Service { s.clock = f; return s }

// Log appends one entry to the caller's tenant chain. The actor comes from
// the context, which every authenticated service path carries. Because the
// repo call runs through db.QuerierFrom it joins the caller's transaction
// when there is one — a rolled-back mutation leaves no audit row, and a
// failed audit write rolls back (fails) the mutation. No silent gaps.
func (s *Service) Log(ctx context.Context, action, entity, entityID, summary string, detail any) error {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return fmt.Errorf("audit: no actor on context: %w", authz.ErrDenied{})
	}
	var raw []byte
	if detail != nil {
		b, err := json.Marshal(detail)
		if err != nil {
			return fmt.Errorf("audit: detail: %w", err)
		}
		raw = b
	}
	// RunInTenantTx joins the caller's transaction when there is one (so an
	// audit row commits or rolls back with the mutation it records). When
	// there is none — token handlers, SLA config — it provides one anyway:
	// three autocommit statements would release the chain-head lock between
	// SELECT and INSERT, letting concurrent appends claim the same seq (the
	// unique (tenant_id, seq) index turns that race into a spurious 500).
	var err error
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, _ db.Querier) error {
		_, err := repo.NewAudit(db.QuerierFrom(ctx, s.pool)).
			AuditAppend(ctx, a.TenantID, a.UserID, a.Name, action, entity, entityID, summary, raw, s.clock())
		return err
	})
	if err != nil {
		return fmt.Errorf("audit: log %s: %w", action, err)
	}
	return nil
}

// Query narrows the trail listing/export.
type Query struct {
	ActorID  string
	Entity   string
	EntityID string
	Action   string
	From     *time.Time
	To       *time.Time
	Limit    int
	Cursor   string
}

// List pages the trail newest-first. Behind audit:read.
func (s *Service) List(ctx context.Context, q Query) ([]repo.AuditEntry, string, error) {
	if err := authz.Require(ctx, authz.AuditRead); err != nil {
		return nil, "", err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, "", fmt.Errorf("audit: no actor on context: %w", authz.ErrDenied{})
	}
	f := repo.AuditFilter{
		ActorID:  q.ActorID,
		Entity:   q.Entity,
		EntityID: q.EntityID,
		Action:   q.Action,
		From:     q.From,
		To:       q.To,
		Limit:    q.Limit,
		Cursor:   q.Cursor,
	}
	return repo.NewAudit(db.QuerierFrom(ctx, s.pool)).AuditList(ctx, a.TenantID, f)
}

// WriteCSV streams the filtered trail as CSV (governance export). Rows are
// capped per page by the repo; the export pages through everything up to a
// ceiling so a request cannot melt the API.
func (s *Service) WriteCSV(ctx context.Context, q Query, w io.Writer) (int, error) {
	if err := authz.Require(ctx, authz.AuditRead); err != nil {
		return 0, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return 0, fmt.Errorf("audit: no actor on context: %w", authz.ErrDenied{})
	}
	cw := csv.NewWriter(w)
	header := []string{"seq", "occurred_at", "actor", "action", "entity", "entity_id", "summary", "detail", "row_hash"}
	if err := cw.Write(header); err != nil {
		return 0, err
	}
	rest := repo.NewAudit(db.QuerierFrom(ctx, s.pool))
	f := repo.AuditFilter{ActorID: q.ActorID, Entity: q.Entity, EntityID: q.EntityID, Action: q.Action, From: q.From, To: q.To, Limit: 500}
	written := 0
	for {
		rows, next, err := rest.AuditList(ctx, a.TenantID, f)
		if err != nil {
			return written, err
		}
		for _, e := range rows {
			rec := []string{
				strconv.FormatInt(e.Seq, 10),
				e.OccurredAt.UTC().Format(time.RFC3339Nano),
				csvCell(e.ActorName), csvCell(e.Action), csvCell(e.Entity), csvCell(e.EntityID), csvCell(e.Summary),
				csvCell(string(e.Detail)), csvCell(e.RowHash),
			}
			if err := cw.Write(rec); err != nil {
				return written, err
			}
			written++
		}
		if next == "" || written >= 10_000 {
			break
		}
		f.Cursor = next
	}
	cw.Flush()
	return written, cw.Error()
}

// csvCell neutralizes spreadsheet formula injection: audit summaries and
// details carry user text (ticket titles, comments), and a cell starting with
// = + - @ or TAB/CR evaluates inside Excel the moment an admin opens the
// export. Leading apostrophe makes every spreadsheet treat it as literal text.
func csvCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// VerifyReport is the result of a full chain re-computation.
type VerifyReport struct {
	Valid       bool   `json:"valid"`
	RowsChecked int64  `json:"rows_checked"`
	HeadSeq     int64  `json:"head_seq"`
	HeadHash    string `json:"head_hash"`
	Anchor      string `json:"anchor,omitempty"` // hex hash retention left, or "genesis"
	PurgedRows  int64  `json:"purged_rows"`
	FirstBadSeq int64  `json:"first_bad_seq,omitempty"`
	FirstBadID  string `json:"first_bad_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Verify recomputes every row hash and every link for the caller's tenant,
// then reconciles with the chain head: a deleted tail or an off-the-books
// purge shows up as rows_checked+purged != head.seq or a hash mismatch.
func (s *Service) Verify(ctx context.Context) (VerifyReport, error) {
	if err := authz.Require(ctx, authz.AuditRead); err != nil {
		return VerifyReport{}, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return VerifyReport{}, fmt.Errorf("audit: no actor on context: %w", authz.ErrDenied{})
	}
	rest := repo.NewAudit(db.QuerierFrom(ctx, s.pool))
	var rep VerifyReport

	headHash, headSeq, purgedTotal, err := rest.AuditChainState(ctx, a.TenantID)
	if err != nil {
		return rep, err
	}
	rep.HeadSeq = headSeq
	rep.HeadHash = hex.EncodeToString(headHash)

	anchor, _, anchorErr := rest.AuditAnchor(ctx, a.TenantID)
	expectedPrev := []byte(nil)
	if anchorErr == nil {
		rep.Anchor = hex.EncodeToString(anchor)
		expectedPrev = anchor
	} else if !errors.Is(anchorErr, repo.ErrNoAuditAnchor) {
		return rep, anchorErr
	} else {
		rep.Anchor = "genesis"
	}

	var checked int64
	var lastHash []byte
	afterSeq := int64(0)
	for {
		page, err := rest.AuditChainPages(ctx, a.TenantID, afterSeq, 1000)
		if err != nil {
			return rep, err
		}
		if len(page) == 0 {
			break
		}
		for _, row := range page {
			checked++
			if expectedPrev == nil {
				if len(row.PrevHash) != 0 {
					rep.FirstBadSeq, rep.FirstBadID, rep.Reason = row.Seq, row.ID, "first surviving row must be a chain anchor (prev_hash NULL)"
					return rep, nil
				}
			} else if !bytesEqual(row.PrevHash, expectedPrev) {
				rep.FirstBadSeq, rep.FirstBadID, rep.Reason = row.Seq, row.ID, "prev_hash does not match the previous row (history edited or removed)"
				return rep, nil
			}
			want := repo.AuditHash(row.PrevHash, row.Seq, a.TenantID, row.ActorID, row.ActorName,
				row.Action, row.Entity, row.EntityID, row.Summary, repo.CanonicalJSON(row.Detail), row.OccurredAt)
			if !bytesEqual(want, row.RowHash) {
				rep.FirstBadSeq, rep.FirstBadID, rep.Reason = row.Seq, row.ID, "row_hash does not match the row payload (row edited in place)"
				return rep, nil
			}
			expectedPrev = row.RowHash
			lastHash = row.RowHash
			afterSeq = row.Seq
		}
	}
	rep.RowsChecked = checked
	rep.PurgedRows = purgedTotal

	// Head reconciliation: survivors + purged must account for every seq the
	// chain ever issued, and the newest survivor must be the head itself.
	if checked+purgedTotal != headSeq {
		rep.Reason = fmt.Sprintf("accounting gap: %d rows + %d purged does not equal chain length %d", checked, purgedTotal, headSeq)
		return rep, nil
	}
	if checked > 0 && len(headHash) > 0 && !bytesEqual(lastHash, headHash) {
		rep.Reason = "newest row is not the recorded chain head (tail of the chain was truncated)"
		return rep, nil
	}
	rep.Valid = true
	return rep, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Purge applies the retention window across every tenant with a trail. The
// worker runs it on a timer; it is safe to run more often (no-ops when
// nothing is old enough). Rows vanish only behind the trigger's
// app.audit_purge switch and only after their hash was recorded as the new
// anchor in audit_purges.
func (s *Service) Purge(ctx context.Context) (int64, error) {
	if s.cfg.Audit.RetentionDays <= 0 {
		return 0, nil // keep forever
	}
	cutoff := s.clock().Add(-time.Duration(s.cfg.Audit.RetentionDays) * 24 * time.Hour)
	tenants, err := repo.NewAudit(s.pool).AuditTenantsWithTrail(ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, tid := range tenants {
		if err := db.RunInTenantTx(ctx, s.pool, tid, func(ctx context.Context, _ db.Querier) error {
			n, err := repo.NewAudit(db.QuerierFrom(ctx, s.pool)).AuditPurgeBefore(ctx, tid, cutoff)
			total += n
			return err
		}); err != nil {
			s.logger.Warn("audit purge failed", "tenant", tid, "err", err)
		}
	}
	if total > 0 {
		s.logger.Info("audit purge complete", "rows", total, "cutoff", cutoff)
	}
	return total, nil
}
