package emailin

// Ingest is the transport-free heart of the mail gateway: parse (via the same
// notify.ParseInbound the REST inbound path is tested against), dedup by
// Message-ID in the ledger, ensure a requester account, file the incident.
// The IMAP transport above it is thin glue proven by the compose smoke (real
// mailpit mailbox); everything that can corrupt data lives in this seam.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tenantID string
	suffix   string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'EIN') RETURNING id`,
		"ei"+suffix, "EmailIn "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	var adminID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1, 'Admin', 'x') RETURNING id`,
		"admin-"+suffix+"@example.test").Scan(&adminID); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'admin')`, tenantID, adminID); err != nil {
		t.Fatalf("create membership: %v", err)
	}
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}
	return &env{t: t, pool: pool, tenantID: tenantID, suffix: suffix,
		svc: New(cfg, pool, logger, tickets.New(cfg, pool, logger))}
}

func (e *env) ticketCount() int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM tickets WHERE tenant_id = $1`, e.tenantID).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestIngestCreatesRequesterAndTicket(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sender := fmt.Sprintf("pat.%s@example.test", e.suffix)
	// Real-world shape: RFC 2047 subject, multipart/alternative with HTML
	// first (the plain part must still win), Message-ID from the sending MTA.
	raw := []byte("From: Pat Example <" + sender + ">\r\n" +
		"To: support@quikticket.dev\r\n" +
		"Message-Id: <abc123.mta@example.test>\r\n" +
		"Subject: =?UTF-8?B?VmlydHVhbCBkZXNrdG9wIGZhaWxzPw==?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=BB\r\n\r\n" +
		"--BB\r\nContent-Type: text/html\r\n\r\n" +
		"<p>HTML copy <b>ignored</b></p>\r\n" +
		"--BB\r\nContent-Type: text/plain\r\n\r\n" +
		"VDI session black-screens on wake. Log out and in fixes it.\r\n" +
		"--BB--\r\n")

	ticketID, err := e.svc.Ingest(ctx, e.tenantID, raw, 7, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if ticketID == "" {
		t.Fatal("no ticket id returned")
	}

	// Requester auto-created, password-less, member as requester.
	var uid, hash, role string
	// users.email is citext; the ::text cast keeps the parameter one type.
	if err := e.pool.QueryRow(ctx, `
		SELECT u.id, u.password_hash, m.role
		FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE u.email::text = $1 AND m.tenant_id = $2`, strings.ToLower(sender), e.tenantID,
	).Scan(&uid, &hash, &role); err != nil {
		t.Fatalf("requester not auto-created: %v", err)
	}
	if hash == "x" || hash == "" {
		t.Errorf("imported account must have an unverifyable hash, got %q", hash)
	}
	if role != "requester" {
		t.Errorf("role: %s", role)
	}

	var title, desc, source, requester string
	if err := e.pool.QueryRow(ctx,
		`SELECT title, description, source, requester_id::text FROM tickets WHERE id = $1`, ticketID,
	).Scan(&title, &desc, &source, &requester); err != nil {
		t.Fatal(err)
	}
	if title != "Virtual desktop fails?" { // decoded from =?UTF-8?B?...?=
		t.Errorf("subject decoding: %q", title)
	}
	if !strings.Contains(desc, "black-screens") || strings.Contains(desc, "ignored") {
		t.Errorf("body must be the plain part, got %q", desc)
	}
	if source != "email" {
		t.Errorf("provenance: %q", source)
	}
	if requester != uid {
		t.Errorf("ticket requester %q != sender account %q", requester, uid)
	}

	// Ledger: one claimed→created row wired to the ticket.
	var status, msgID string
	if err := e.pool.QueryRow(ctx, `
		SELECT status, message_id FROM email_ingestions WHERE tenant_id = $1`, e.tenantID,
	).Scan(&status, &msgID); err != nil {
		t.Fatal(err)
	}
	if status != "created" || msgID != "<abc123.mta@example.test>" {
		t.Errorf("ledger: %s %s", status, msgID)
	}

	// Redelivery (server did not flag Seen, poll re-reads the batch): no
	// second ticket, no second ledger row. That is the crash-safety claim.
	if _, err := e.svc.Ingest(ctx, e.tenantID, raw, 7, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if e.ticketCount() != 1 {
		t.Fatalf("duplicate Message-ID created a second ticket")
	}
}

func TestIngestCrashAfterClaimRetriesWithoutLosingMessage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sender := fmt.Sprintf("fault.%s@example.test", e.suffix)
	messageID := "<fault-window." + e.suffix + "@example.test>"
	raw := []byte("From: Fault Window <" + sender + ">\r\n" +
		"Message-Id: " + messageID + "\r\n" +
		"Subject: retry this message\r\n\r\n" +
		"the first attempt stops after claiming the ledger row\r\n")

	crash := errors.New("simulated crash after ledger claim")
	e.svc.afterClaim = func() error { return crash }
	if _, err := e.svc.Ingest(ctx, e.tenantID, raw, 77, "INBOX"); !errors.Is(err, crash) {
		t.Fatalf("first ingest error = %v, want simulated crash", err)
	}

	var ledgerRows, requesterRows int
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*) FROM email_ingestions WHERE tenant_id = $1 AND message_id = $2`,
		e.tenantID, messageID).Scan(&ledgerRows); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE email::text = $1`, sender).Scan(&requesterRows); err != nil {
		t.Fatal(err)
	}
	if ledgerRows != 0 || requesterRows != 0 || e.ticketCount() != 0 {
		t.Fatalf("crashed transaction left ledger=%d requester=%d tickets=%d",
			ledgerRows, requesterRows, e.ticketCount())
	}

	e.svc.afterClaim = nil
	ticketID, err := e.svc.Ingest(ctx, e.tenantID, raw, 77, "INBOX")
	if err != nil {
		t.Fatalf("retry ingest: %v", err)
	}
	if ticketID == "" || e.ticketCount() != 1 {
		t.Fatalf("retry produced ticket %q with %d tickets", ticketID, e.ticketCount())
	}
	var status string
	if err := e.pool.QueryRow(ctx,
		`SELECT status FROM email_ingestions WHERE tenant_id = $1 AND message_id = $2`,
		e.tenantID, messageID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "created" {
		t.Fatalf("retry ledger status = %q, want created", status)
	}
}

func TestIngestForgivingPaths(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// Subjectless but otherwise fine: still a ticket, honest placeholder.
	raw := []byte("From: anon." + e.suffix + "@example.test\r\n" +
		"Message-Id: <nosubj@example.test>\r\n\r\nprinter on fire, second floor\r\n")
	ticketID, err := e.svc.Ingest(ctx, e.tenantID, raw, 8, "INBOX")
	if err != nil {
		t.Fatalf("subjectless mail must still file: %v", err)
	}
	var title string
	if err := e.pool.QueryRow(ctx, `SELECT title FROM tickets WHERE id=$1`, ticketID).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "(no subject)" {
		t.Errorf("title: %q", title)
	}

	// Missing Message-ID: identity falls back to a content hash so even
	// re-delivery of the same blob dedups.
	raw2 := []byte("From: hash." + e.suffix + "@example.test\r\nSubject: no msgid\r\n\r\nbody\r\n")
	if _, err := e.svc.Ingest(ctx, e.tenantID, raw2, 9, "INBOX"); err != nil {
		t.Fatal(err)
	}
	var synth string
	if err := e.pool.QueryRow(ctx,
		`SELECT message_id FROM email_ingestions WHERE subject = 'no msgid'`).Scan(&synth); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(synth, "sha256:") {
		t.Errorf("synthetic message id: %q", synth)
	}
	if _, err := e.svc.Ingest(ctx, e.tenantID, raw2, 9, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if e.ticketCount() != 2 {
		t.Fatalf("hash-dedup failed: %d tickets", e.ticketCount())
	}

	// Not mail at all (no headers): recorded as failed, never silently lost.
	// The error wraps errFailureRecorded only because the failed ledger row
	// committed — that is what lets the poller mark the message Seen.
	before := e.ticketCount()
	if _, err := e.svc.Ingest(ctx, e.tenantID, []byte("just bytes, no headers\x00"), 10, "INBOX"); err == nil {
		t.Fatal("expected a failure for a sender-less blob")
	} else if !errors.Is(err, errFailureRecorded) {
		t.Fatalf("poison failure must be durable, got %v", err)
	}
	if e.ticketCount() != before {
		t.Error("unreadable blob created a ticket")
	}
	var status, errMsg string
	if err := e.pool.QueryRow(ctx, `
		SELECT status, error FROM email_ingestions
		WHERE subject = '(unreadable message)'`).Scan(&status, &errMsg); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || errMsg == "" {
		t.Errorf("poison message ledger: %s / %s", status, errMsg)
	}
}

// A store rejection before the ledger commit must not look like a recorded
// poison failure. PollOnce leaves those messages Unseen.
func TestIngestStoreFailureIsNotDurable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	raw := []byte("From: storefail." + e.suffix + "@example.test\r\n" +
		"Message-Id: <storefail." + e.suffix + "@example.test>\r\n" +
		"Subject: will not commit\r\n\r\nbody\r\n")
	_, err := e.svc.Ingest(ctx, "00000000-0000-0000-0000-000000000000", raw, 12, "INBOX")
	if err == nil {
		t.Fatal("expected a store error for an unknown tenant")
	}
	if errors.Is(err, errFailureRecorded) {
		t.Fatalf("uncommitted ingest reported a durable failure: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM email_ingestions WHERE message_id = $1`,
		"<storefail."+e.suffix+"@example.test>").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("failed insert left %d ledger rows", n)
	}
}

func TestIngestExistingUserKeepsIdentity(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var adminEmail string
	if err := e.pool.QueryRow(ctx,
		`SELECT email FROM users WHERE display_name = 'Admin' AND email LIKE $1`,
		"%"+e.suffix+"%").Scan(&adminEmail); err != nil {
		t.Fatal(err)
	}
	raw := []byte("From: " + adminEmail + "\r\nMessage-Id: <from-admin@example.test>\r\n" +
		"Subject: mail from an agent\r\n\r\nhello\r\n")
	ticketID, err := e.svc.Ingest(ctx, e.tenantID, raw, 11, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	// The account must not be downgraded to requester by inbound mail.
	var role string
	if err := e.pool.QueryRow(ctx,
		`SELECT m.role FROM memberships m JOIN users u ON u.id = m.user_id WHERE lower(u.email) = $1`,
		strings.ToLower(adminEmail)).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "admin" {
		t.Errorf("inbound mail changed role to %s", role)
	}
	var source string
	if err := e.pool.QueryRow(ctx, `SELECT source FROM tickets WHERE id=$1`, ticketID).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if source != "email" {
		t.Errorf("source: %s", source)
	}
}

// A vacation responder must never become a ticket: our notification mail
// would re-trigger it, and the loop only ends when a mailbox fills up.
func TestIngestIgnoresAutoReplies(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sender := fmt.Sprintf("ooo.%s@example.test", e.suffix)
	raw := []byte("From: " + sender + "\r\n" +
		"To: support@quikticket.dev\r\n" +
		"Message-Id: <ooo-" + e.suffix + "@example.test>\r\n" +
		"Auto-Submitted: auto-replied\r\n" +
		"Subject: Out of office\r\n\r\n" +
		"I am away until November and will respond then.\r\n")

	id, err := e.svc.Ingest(ctx, e.tenantID, raw, 99, "INBOX")
	if err != nil {
		t.Fatalf("ingest of an auto-reply must be a silent ignore, got %v", err)
	}
	if id != "" {
		t.Fatalf("auto-reply produced ticket %s — loop guard failed", id)
	}
	var userLeft, ledgerLeft int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE email::text = $1`, sender).Scan(&userLeft); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM email_ingestions WHERE tenant_id = $1`, e.tenantID).Scan(&ledgerLeft); err != nil {
		t.Fatal(err)
	}
	if userLeft != 0 || ledgerLeft != 0 {
		t.Errorf("auto-reply left %d users, %d ledger rows; expected none of either", userLeft, ledgerLeft)
	}
}

func TestIngestReplyThreadsOntoExistingTicketIgnoresCC(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sender := fmt.Sprintf("alice.%s@example.test", e.suffix)
	ccColleague := fmt.Sprintf("bob.%s@example.test", e.suffix)

	// 1. Initial email creates a ticket.
	initial := []byte("From: Alice <" + sender + ">\r\n" +
		"To: support@quikticket.dev\r\n" +
		"Message-Id: <init-" + e.suffix + "@example.test>\r\n" +
		"Subject: Laptop screen flickering\r\n\r\n" +
		"My external display flickers every 10 minutes.\r\n")
	ticketID, err := e.svc.Ingest(ctx, e.tenantID, initial, 101, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var number string
	if err := e.pool.QueryRow(ctx, `SELECT number FROM tickets WHERE id = $1`, ticketID).Scan(&number); err != nil {
		t.Fatal(err)
	}

	// 2. Reply referencing <ticket-ein-1000@quikticket.local> in In-Reply-To, with a CC and quoted history.
	reply := []byte("From: Alice <" + sender + ">\r\n" +
		"To: support@quikticket.dev\r\n" +
		"Cc: Bob <" + ccColleague + ">\r\n" +
		"Message-Id: <reply1-" + e.suffix + "@example.test>\r\n" +
		"In-Reply-To: <ticket-" + strings.ToLower(number) + "@quikticket.local>\r\n" +
		"Subject: Re: [" + number + "] Laptop screen flickering\r\n\r\n" +
		"I swapped the HDMI cable and it still happens.\r\n\r\n" +
		"On Tue, Oct 20, 2026 at 10:00 AM Support wrote:\r\n" +
		"> Please try another cable.\r\n")
	replyTicketID, err := e.svc.Ingest(ctx, e.tenantID, reply, 102, "INBOX")
	if err != nil {
		t.Fatalf("reply ingest failed: %v", err)
	}
	if replyTicketID != ticketID {
		t.Fatalf("reply created new ticket %s instead of threading onto %s", replyTicketID, ticketID)
	}

	// Verify comment was added with quoted history stripped.
	var body string
	if err := e.pool.QueryRow(ctx,
		`SELECT body FROM ticket_comments WHERE ticket_id = $1 ORDER BY created_at DESC LIMIT 1`,
		ticketID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "swapped the HDMI cable") || strings.Contains(body, "Please try another cable") {
		t.Errorf("unexpected threaded comment body: %q", body)
	}

	// Cc lines must not auto-watch tickets; that would let forged headers add observers.
	var watcherCount int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM ticket_participants tp
		JOIN users u ON u.id = tp.user_id
		WHERE tp.ticket_id = $1 AND lower(u.email::text) = $2`,
		ticketID, strings.ToLower(ccColleague)).Scan(&watcherCount); err != nil {
		t.Fatal(err)
	}
	if watcherCount != 0 {
		t.Errorf("CC address %s must not become a watcher on ticket %s, count=%d", ccColleague, number, watcherCount)
	}
}

func TestIngestAdminFromWithoutDMARCCannotCommentOnForeignTicket(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	requester := fmt.Sprintf("victim.%s@example.test", e.suffix)
	initial := []byte("From: " + requester + "\r\n" +
		"Message-Id: <victim-" + e.suffix + "@example.test>\r\n" +
		"Subject: Payroll glitch\r\n\r\nplease fix my paycheck\r\n")
	ticketID, err := e.svc.Ingest(ctx, e.tenantID, initial, 301, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var number string
	if err := e.pool.QueryRow(ctx, `SELECT number FROM tickets WHERE id = $1`, ticketID).Scan(&number); err != nil {
		t.Fatal(err)
	}
	var adminEmail string
	if err := e.pool.QueryRow(ctx,
		`SELECT email FROM users WHERE display_name = 'Admin' AND email LIKE $1`,
		"%"+e.suffix+"%").Scan(&adminEmail); err != nil {
		t.Fatal(err)
	}
	spoof := []byte("From: " + adminEmail + "\r\n" +
		"Message-Id: <admin-spoof-" + e.suffix + "@example.test>\r\n" +
		"In-Reply-To: <ticket-" + strings.ToLower(number) + "@quikticket.local>\r\n" +
		"Subject: Re: [" + number + "] Payroll glitch\r\n\r\nstaff comment via forged From\r\n")
	otherID, err := e.svc.Ingest(ctx, e.tenantID, spoof, 302, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if otherID == ticketID {
		t.Fatal("spoofed admin From must not append a comment to another user's ticket without DMARC")
	}
	var comments int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM ticket_comments WHERE ticket_id = $1`, ticketID).Scan(&comments); err != nil {
		t.Fatal(err)
	}
	if comments != 0 {
		t.Fatalf("foreign ticket gained %d comments from spoofed admin mail", comments)
	}
}

func TestIngestGuessedTicketReferenceCreatesStandalone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	requester := fmt.Sprintf("owner.%s@example.test", e.suffix)
	initial := []byte("From: " + requester + "\r\n" +
		"Message-Id: <owner-" + e.suffix + "@example.test>\r\n" +
		"Subject: Private payroll question\r\n\r\noriginal body\r\n")
	existingID, err := e.svc.Ingest(ctx, e.tenantID, initial, 201, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var number string
	if err := e.pool.QueryRow(ctx, `SELECT number FROM tickets WHERE id = $1`, existingID).Scan(&number); err != nil {
		t.Fatal(err)
	}

	outsider := fmt.Sprintf("outsider.%s@example.test", e.suffix)
	guessed := []byte("From: " + outsider + "\r\n" +
		"Message-Id: <guess-" + e.suffix + "@example.test>\r\n" +
		"Subject: Re: [" + number + "] let me in\r\n\r\nunauthorized thread body\r\n")
	standaloneID, err := e.svc.Ingest(ctx, e.tenantID, guessed, 202, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if standaloneID == existingID {
		t.Fatal("uninvolved sender hijacked an existing ticket thread")
	}
	var comments, participants int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM ticket_comments WHERE ticket_id = $1`, existingID).Scan(&comments); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM ticket_participants p
		JOIN users u ON u.id = p.user_id
		WHERE p.ticket_id = $1 AND u.email::text = $2`, existingID, outsider).Scan(&participants); err != nil {
		t.Fatal(err)
	}
	if comments != 0 || participants != 0 {
		t.Fatalf("guessed reference changed existing ticket: comments=%d participants=%d", comments, participants)
	}
}
