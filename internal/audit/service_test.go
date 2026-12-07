package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// The tamper-evidence promise in test form: honest appends verify, a single
// edited row does not, the trigger refuses in-place edits, and retention
// removes rows without breaking verifiability.

func testService(t *testing.T, retentionDays int) *Service {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db`")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Audit.RetentionDays = retentionDays
	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(cfg, pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// newTenant creates a throwaway tenant (audit tables cascade from it) and an
// admin actor context whose grant passes audit:read.
func newTenant(t *testing.T, svc *Service) context.Context {
	t.Helper()
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	slug := "au" + hex.EncodeToString(buf[:])
	ctx := context.Background()
	var id string
	if err := svc.pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name) VALUES ($1, 'audit test') RETURNING id::text`, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Cascading through the immutable table proves the trigger honors
		// tenant teardown (GDPR / tenant removal), which it must.
		if _, err := svc.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1::uuid`, id); err != nil {
			t.Errorf("tenant cleanup: %v", err)
		}
	})
	a := tenant.Actor{TenantID: id, UserID: uuid.NewString(), Email: "boss@test.local", Name: "boss", Role: tenant.RoleAdmin}
	ctx = tenant.WithActor(ctx, a)
	return authz.WithGrant(ctx, authz.GrantFor(a, nil))
}

func TestChainVerifyAndTamperDetection(t *testing.T) {
	svc := testService(t, 0)
	ctx := newTenant(t, svc)

	for i := 0; i < 3; i++ {
		if err := svc.Log(ctx, "test.action", "widget", "w1", fmt.Sprintf("tick %d", i), map[string]any{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := svc.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Valid || rep.RowsChecked != 3 || rep.Anchor != "genesis" {
		t.Fatalf("clean chain: %+v", rep)
	}

	actor, ok := tenant.FromContext(ctx)
	if !ok {
		t.Fatal("no actor on context")
	}
	tid := actor.TenantID
	// Guard against reusing a row from another tenant (the lesson of a flake
	// that once forged a fake row into the demo tenant's chain): the head row
	// must belong to this tenant and hold exactly this chain's length.
	var headLen int64
	if err := svc.pool.QueryRow(ctx, `SELECT seq FROM audit_chain WHERE tenant_id = $1::uuid`, tid).Scan(&headLen); err != nil {
		t.Fatal(err)
	}
	if headLen != 3 {
		t.Fatalf("head seq = %d, want 3 (this test wrote 3 rows)", headLen)
	}
	// The classic cover-up — rewrite a row in place — must be refused outright.
	if _, err := svc.pool.Exec(ctx, `UPDATE audit_log SET summary = 'innocent'`); err == nil {
		t.Fatal("UPDATE on audit_log succeeded; trigger is not guarding")
	}
	// A quiet delete likewise.
	if _, err := svc.pool.Exec(ctx, `DELETE FROM audit_log WHERE seq = 2`); err == nil {
		t.Fatal("unsanctioned DELETE on audit_log succeeded")
	}

	// The hash-level attack: insert a row straight into the table (bypassing
	// AuditAppend) with a well-formed but wrong hash, chained to the real
	// head. The verifier must name it by seq.
	var headHash []byte
	var headSeq int64
	if err := svc.pool.QueryRow(ctx,
		`SELECT last_hash, seq FROM audit_chain WHERE tenant_id = $1::uuid`, tid).
		Scan(&headHash, &headSeq); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.pool.Exec(ctx, `
		INSERT INTO audit_log (tenant_id, actor_name, action, entity, entity_id, summary, detail,
		                       occurred_at, prev_hash, row_hash, seq)
		VALUES ($1::uuid, 'ghost', 'test.action', 'widget', 'w9', 'fabricated', '{}'::jsonb,
		        now(), $2, decode('deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef','hex'), $3)`,
		tid, headHash, headSeq+1); err != nil {
		t.Fatal(err)
	}
	rep, err = svc.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Valid {
		t.Fatal("fabricated row verified as valid")
	}
	if rep.FirstBadSeq != headSeq+1 {
		t.Errorf("first bad seq = %d, want %d (%s)", rep.FirstBadSeq, headSeq+1, rep.Reason)
	}
}

func TestRetentionPurgeKeepsChainVerifiable(t *testing.T) {
	svc := testService(t, 1) // 1 day retention
	ctx := newTenant(t, svc)

	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	clk := now.Add(-72 * time.Hour)
	svc.WithClock(func() time.Time { return clk })
	if err := svc.Log(ctx, "test.old", "widget", "w1", "aged entry", nil); err != nil {
		t.Fatal(err)
	}
	clk = now
	if err := svc.Log(ctx, "test.fresh", "widget", "w1", "recent entry", nil); err != nil {
		t.Fatal(err)
	}

	n, err := svc.Purge(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("purged %d rows, want 1", n)
	}

	rep, err := svc.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Valid {
		t.Fatalf("chain invalid after honest purge: %+v", rep)
	}
	if rep.RowsChecked != 1 || rep.PurgedRows != 1 || rep.Anchor == "genesis" {
		t.Errorf("post-purge report: %+v, want 1 row + 1 purged + real anchor", rep)
	}

	// Head reconciliation must catch the sneak delete: remove the survivor
	// through the purge switch but without recording a purge. The accounting
	// (survivors + purged != chain length) exposes it.
	c, err := svc.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	for _, stmt := range []string{
		"BEGIN",
		"SET LOCAL app.audit_purge = 'on'",
		"DELETE FROM audit_log WHERE action = 'test.fresh'",
		"COMMIT",
	} {
		if _, err := c.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	rep, err = svc.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Valid {
		t.Fatal("unrecorded delete went unnoticed")
	}
}

func TestConcurrentAppendsSerialize(t *testing.T) {
	// The head lock must hold across read-insert-advance even when appends
	// arrive from independent requests (no ambient transaction): N parallel
	// writers, N unique seqs, chain intact afterwards.
	svc := testService(t, 0)
	ctx := newTenant(t, svc)

	const n = 20
	errc := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func(i int) {
			<-start
			errc <- svc.Log(ctx, "test.concurrent", "widget", fmt.Sprintf("w%d", i), "parallel", map[string]any{"i": i})
		}(i)
	}
	close(start)
	for i := 0; i < n; i++ {
		if err := <-errc; err != nil {
			t.Fatalf("concurrent append %d: %v", i, err)
		}
	}
	rep, err := svc.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Valid || rep.RowsChecked != n {
		t.Fatalf("after %d concurrent appends: %+v", n, rep)
	}
}

func TestAuditHashIsDeterministicAndChained(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := func(prev []byte, summary string) string {
		return hex.EncodeToString(repo.AuditHash(prev, 7, "tenant", "actor", "name",
			"act", "ent", "eid", summary, []byte("{}"), at))
	}
	first := h(nil, "one")
	if first != h(nil, "one") {
		t.Error("same inputs produced different hashes")
	}
	if h(nil, "one") == h(nil, "two") {
		t.Error("payload change did not change the hash")
	}
	prev := make([]byte, 32)
	prev[31] = 1
	if h(nil, "one") == h(prev, "one") {
		t.Error("prev-hash change did not change the hash")
	}
	// Length-prefixed fields must not let shifted boundaries collide.
	if hex.EncodeToString(repo.AuditHash(nil, 1, "ab", "c", "", "", "", "", "", nil, at)) ==
		hex.EncodeToString(repo.AuditHash(nil, 1, "a", "bc", "", "", "", "", "", nil, at)) {
		t.Error("field boundary shift collided")
	}
}
