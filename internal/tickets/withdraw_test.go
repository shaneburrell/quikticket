package tickets

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
)

// Withdraw is the requester-owned close edge for requests that never left
// approval — created because catalog cancel used to leak live tickets. It
// must stay hard-scoped: own ticket, awaiting_approval only, comment required.
func TestWithdrawOwnRequest(t *testing.T) {
	e := newEnv(t)
	req := e.create(e.as("requester"), CreateInput{
		Type: "service_request", Title: "vpn token stuck", Status: "awaiting_approval",
	})
	if req.Status != "awaiting_approval" {
		t.Fatalf("fixture: %s", req.Status)
	}
	// The comment is what makes a withdrawal auditable; without it, refuse.
	if _, err := e.svc.Withdraw(e.as("requester"), req.Number, "  "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("withdraw without comment: %v", err)
	}
	out, err := e.svc.Withdraw(e.as("requester"), req.Number, "got it working another way")
	if err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if out.Status != "closed" {
		t.Fatalf("withdrawn ticket is %s, want closed", out.Status)
	}
	// Second withdrawal: no longer in the withdrawable state.
	if _, err := e.svc.Withdraw(e.as("requester"), req.Number, "again"); !errors.Is(err, ErrTransition) {
		t.Fatalf("withdraw twice: %v", err)
	}
}

func TestWithdrawScopeGates(t *testing.T) {
	e := newEnv(t)
	theirs := e.create(e.as("agent"), CreateInput{
		Type: "service_request", Title: "agent's own request", Status: "awaiting_approval",
	})
	// A requester cannot see someone else's ticket, so the answer matches a miss.
	if _, err := e.svc.Withdraw(e.as("requester"), theirs.Number, "not mine but hi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("withdraw someone else's ticket: %v", err)
	}
	// A staff member with transition rights still cannot withdraw another
	// user's request — this edge belongs to the requester alone.
	if _, err := e.svc.Withdraw(e.as("admin"), theirs.Number, "tidying"); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("admin withdrawing another's request: %v", err)
	}
	// Own ticket, but a status with live staff workflow: not withdrawable.
	mine := e.create(e.as("agent"), CreateInput{
		Type: "service_request", Title: "already in flight", Status: "in_progress",
		RequesterID: e.users["requester"],
	})
	if _, err := e.svc.Withdraw(e.as("requester"), mine.Number, "too late"); !errors.Is(err, ErrTransition) {
		t.Fatalf("withdraw in_progress ticket: %v", err)
	}
}

// Mutation endpoints on an unknown ticket ref must answer like GET does
// (404), not 500. The FOR UPDATE lookup once returned the driver's raw
// ErrNoRows, which no caller mapping recognized: transition, update and
// withdraw all 500'd on junk refs while comments/rate answered 404.
func TestUnknownRefIsNotFoundNotCrash(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	for _, ref := range []string{"NOPE", "INC-99999999", "01a135ee-0000-7000-8000-000000000000"} {
		if _, _, err := e.svc.Transition(ctx, ref, TransitionInput{To: "in_progress"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("transition %s: %v, want ErrNotFound", ref, err)
		}
		if _, err := e.svc.Update(ctx, ref, UpdateInput{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update %s: %v, want ErrNotFound", ref, err)
		}
		if _, err := e.svc.Withdraw(ctx, ref, "ghost"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("withdraw %s: %v, want ErrNotFound", ref, err)
		}
	}
}

// A withdrawal moves state, so the governance trail must show it — same
// audit contract as a staff transition (found by auditing my own endpoint:
// the ticket closed while /audit stayed silent).
func TestWithdrawLeavesAuditRow(t *testing.T) {
	e := newEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	e.svc.WithAudit(audit.New(cfg, e.pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	req := e.create(e.as("requester"), CreateInput{
		Type: "service_request", Title: "audited withdrawal", Status: "awaiting_approval",
	})
	if _, err = e.svc.Withdraw(e.as("requester"), req.Number, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	var action, summary string
	err = e.pool.QueryRow(context.Background(),
		`SELECT action, summary FROM audit_log WHERE entity_id = $1 ORDER BY occurred_at DESC LIMIT 1`,
		req.Number).Scan(&action, &summary)
	if err != nil {
		t.Fatalf("no audit row for withdrawn %s: %v", req.Number, err)
	}
	if action != "ticket.transition" || summary != "awaiting_approval → closed" {
		t.Fatalf("audit row = %s / %s", action, summary)
	}
}

// The title CHECK (3-300) lives in the migration; the update path validated
// only the floor, so a 100k title reached Postgres and 500'd (the create
// path has always capped). Mirror the DB bound on both ends of an update.
func TestTitleCapOnUpdate(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	tk := e.create(ctx, CreateInput{Type: "incident", Title: "title bound probe"})
	long := strings.Repeat("长", MaxTitleLength+1) // runes, not bytes
	if _, err := e.svc.Update(ctx, tk.Number, UpdateInput{Title: &long}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update with %d-rune title: %v, want ErrInvalid", MaxTitleLength+1, err)
	}
	ok := strings.Repeat("长", MaxTitleLength)
	if _, err := e.svc.Update(ctx, tk.Number, UpdateInput{Title: &ok}); err != nil {
		t.Fatalf("update with exactly %d runes: %v", MaxTitleLength, err)
	}
}

// Links are a set: re-adding the identical triple is a silent no-op (was
// 500 via unique violation), while a second parent_of/duplicate_of target
// is a real constraint clash and must be an honest 400 — not a 500.
func TestLinkSetSemantics(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	a := e.create(ctx, CreateInput{Type: "incident", Title: "link set a"})
	b := e.create(ctx, CreateInput{Type: "incident", Title: "link set b"})
	c := e.create(ctx, CreateInput{Type: "incident", Title: "link set c"})
	if err := e.svc.AddLink(ctx, a.ID, b.ID, "caused_by"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AddLink(ctx, a.ID, b.ID, "caused_by"); err != nil {
		t.Fatalf("identical re-add must be idempotent: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ticket_links WHERE source_id = $1`, a.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("duplicate add produced %d rows, want 1", n)
	}
	if err := e.svc.AddLink(ctx, a.ID, c.ID, "child_of"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AddLink(ctx, a.ID, b.ID, "child_of"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("second child_of parent: %v, want ErrInvalid", err)
	}
}
