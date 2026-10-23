package emailin

// Transport proof for the IMAP poller: a real go-imap server (their own
// memory backend) runs in-process on loopback, real protocol bytes on the
// wire, and PollOnce sweeps it exactly as it would sweep a provider mailbox.
// mailpit (the compose catcher) speaks SMTP/POP3 but not IMAP, so container
// E2E for this path lives here instead — nothing is stubbed between the
// service and the socket.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	imap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	imapserver "github.com/emersion/go-imap/server"
)

func TestPollOnceAgainstLiveIMAPServer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	mem := memory.New() // ships user "username"/"password", INBOX, one message
	user, err := mem.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	mbox, err := user.GetMailbox("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	probe := "imap-probe." + e.suffix + "@example.test"
	e.seedMember(probe, "Probe", "requester")
	for _, raw := range []string{
		trustedAuth + "From:" + probe + "\r\n" +
			"Message-Id: <probe1." + e.suffix + "@example.test>\r\n" +
			"Subject: =?UTF-8?Q?Printer=20on=20fire?=\r\n\r\nsecond floor, send help\r\n",
		trustedAuth + "From:" + probe + "\r\n" +
			"Message-Id: <probe2." + e.suffix + "@example.test>\r\n" +
			"Subject: follow-up\r\n\r\nstill on fire\r\n",
	} {
		if err := mbox.CreateMessage(nil, time.Time{}, bytes.NewReader([]byte(raw))); err != nil {
			t.Fatal(err)
		}
	}

	srv := imapserver.New(mem)
	// Loopback-only: allow plaintext LOGIN (real deployments get TLS; the
	// client's TLS branch is exercised by config, the protocol by this test).
	srv.AllowInsecureAuth = true
	if os.Getenv("IMAPDEBUG") != "" {
		srv.Debug = os.Stderr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	cfg := e.svc.cfg
	cfg.Env = "dev"
	cfg.EmailIn.Enabled, cfg.EmailIn.Host, cfg.EmailIn.Port, cfg.EmailIn.TLS = true, host, port, false
	cfg.EmailIn.User, cfg.EmailIn.Password = "username", "password"
	cfg.EmailIn.Mailbox, cfg.EmailIn.Tenant, cfg.EmailIn.PollEvery = "INBOX", "ei"+e.suffix, 0

	if err := e.svc.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	// The memory backend seeds one message of its own but flags it Seen
	// (wire: SEARCH UNSEEN matched only our two probes), so exactly 2 land.
	var total, created int
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE status = 'created') FROM email_ingestions WHERE tenant_id = $1`,
		e.tenantID).Scan(&total, &created); err != nil {
		t.Fatal(err)
	}
	if total != 2 || created != 2 {
		t.Fatalf("ledger after sweep: %d rows / %d created, want 2/2", total, created)
	}
	if e.ticketCount() != 2 {
		t.Fatalf("tickets after sweep: %d, want 2", e.ticketCount())
	}

	// Sweep again: everything is Seen now, and even if it were not, the
	// Message-ID ledger refuses doubles. Either way: nothing new.
	if err := e.svc.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if e.ticketCount() != 2 {
		t.Fatalf("second sweep created duplicates: %d tickets", e.ticketCount())
	}

	// Decoded subjects landed: RFC 2047 Q-encoding unfolded on the way in.
	rows, err := e.pool.Query(ctx, `SELECT title FROM tickets WHERE tenant_id = $1`, e.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	titles := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, s)
	}
	rows.Close()
	joined := strings.Join(titles, "|")
	if !strings.Contains(joined, "Printer on fire") || !strings.Contains(joined, "follow-up") {
		t.Fatalf("decoded subjects missing from %q", joined)
	}
}

// Seen follows a durable outcome only. A created ticket and an autoreply
// (empty-id success) are marked Seen, and so is a poison message whose
// failed ledger row committed. A message the store rejects before that
// commit stays Unseen so the next sweep can retry it.
func TestPollOnceSeenFollowsDurableOutcome(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	mem := memory.New()
	user, err := mem.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	mbox, err := user.GetMailbox("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	okSender := "imap-ok." + e.suffix + "@example.test"
	e.seedMember(okSender, "OK", "requester")
	msgs := []string{
		trustedAuth + "From: " + okSender + "\r\n" +
			"Message-Id: <ok." + e.suffix + "@example.test>\r\n" +
			"Subject: real request\r\n\r\nplease help\r\n",
		"From: imap-ooo." + e.suffix + "@example.test\r\n" +
			"Message-Id: <ooo." + e.suffix + "@example.test>\r\n" +
			"Auto-Submitted: auto-replied\r\n" +
			"Subject: Out of office\r\n\r\naway\r\n",
		"Message-Id: <nosender." + e.suffix + "@example.test>\r\n" +
			"Subject: no sender " + e.suffix + "\r\n\r\nbody without from\r\n",
		// Invalid UTF-8 in Message-ID: the ledger insert cannot commit.
		"From: imap-bad." + e.suffix + "@example.test\r\n" +
			"Message-Id: <bad\xff." + e.suffix + "@example.test>\r\n" +
			"Subject: will not commit\r\n\r\nbody\r\n",
	}
	for _, raw := range msgs {
		if err := mbox.CreateMessage(nil, time.Time{}, bytes.NewReader([]byte(raw))); err != nil {
			t.Fatal(err)
		}
	}

	ln, _ := serveIMAP(t, mem)
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	cfg := e.svc.cfg
	cfg.Env = "dev"
	cfg.EmailIn.Enabled, cfg.EmailIn.Host, cfg.EmailIn.Port, cfg.EmailIn.TLS = true, host, port, false
	cfg.EmailIn.User, cfg.EmailIn.Password = "username", "password"
	cfg.EmailIn.Mailbox, cfg.EmailIn.Tenant, cfg.EmailIn.PollEvery = "INBOX", "ei"+e.suffix, 0

	if err := e.svc.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if e.ticketCount() != 1 {
		t.Fatalf("tickets=%d, want 1 (autoreply and poison must not file)", e.ticketCount())
	}
	var created, failed, total int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'created'),
		       count(*) FILTER (WHERE status = 'failed'),
		       count(*)
		FROM email_ingestions WHERE tenant_id = $1`, e.tenantID).Scan(&created, &failed, &total); err != nil {
		t.Fatal(err)
	}
	if created != 1 || failed != 1 || total != 2 {
		t.Fatalf("ledger created=%d failed=%d total=%d, want 1/1/2", created, failed, total)
	}

	unseen := unseenBodies(t, ln.Addr().String())
	if len(unseen) != 1 || !strings.Contains(unseen[0], "will not commit") {
		t.Fatalf("unseen after sweep = %q, want only the uncommitted message", unseen)
	}

	// A second sweep still leaves that message Unseen and does not file it.
	if err := e.svc.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if e.ticketCount() != 1 {
		t.Fatalf("second sweep tickets=%d, want 1", e.ticketCount())
	}
	unseen = unseenBodies(t, ln.Addr().String())
	if len(unseen) != 1 || !strings.Contains(unseen[0], "will not commit") {
		t.Fatalf("unseen after retry = %q, want the uncommitted message still unseen", unseen)
	}
}

func serveIMAP(t *testing.T, mem *memory.Backend) (net.Listener, *imapserver.Server) {
	t.Helper()
	srv := imapserver.New(mem)
	srv.AllowInsecureAuth = true
	if os.Getenv("IMAPDEBUG") != "" {
		srv.Debug = os.Stderr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	return ln, srv
}

func unseenBodies(t *testing.T, addr string) []string {
	t.Helper()
	c, err := client.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()
	if err := c.Login("username", "password"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	crit := imap.NewSearchCriteria()
	crit.WithoutFlags = []string{imap.SeenFlag}
	uids, err := c.UidSearch(crit)
	if err != nil {
		t.Fatal(err)
	}
	if len(uids) == 0 {
		return nil
	}
	set := new(imap.SeqSet)
	set.AddNum(uids...)
	section := &imap.BodySectionName{Peek: true}
	ch := make(chan *imap.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(set, []imap.FetchItem{section.FetchItem()}, ch)
	}()
	var bodies []string
	for msg := range ch {
		r := msg.GetBody(section)
		if r == nil {
			continue
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(b))
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return bodies
}

func TestPollOnceRejectsPlaintextOutsideDev(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		c.Close()
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	cfg := e.svc.cfg
	cfg.Env = "prod"
	cfg.EmailIn.Enabled = true
	cfg.EmailIn.Host, cfg.EmailIn.Port, cfg.EmailIn.TLS, cfg.EmailIn.StartTLS = host, port, false, false
	cfg.EmailIn.User, cfg.EmailIn.Password = "username", "password"
	cfg.EmailIn.Tenant = "ei" + e.suffix
	cfg.EmailIn.PollEvery = 0
	err = e.svc.PollOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("PollOnce err = %v, want plaintext refusal", err)
	}
	select {
	case <-accepted:
		t.Fatal("plaintext IMAP was dialed")
	default:
	}
}

func TestPollOnceLeavesInvalidUTF8Unseen(t *testing.T) {
	e := newEnv(t)
	mem := memory.New()
	user, err := mem.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	mbox, err := user.GetMailbox("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	raw := "From: badbody." + e.suffix + "@example.test\r\n" +
		"Message-Id: <badbody." + e.suffix + "@example.test>\r\n" +
		"Subject: broken charset\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"caf\xff\r\n"
	if err := mbox.CreateMessage(nil, time.Time{}, bytes.NewReader([]byte(raw))); err != nil {
		t.Fatal(err)
	}
	ln, _ := serveIMAP(t, mem)
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	cfg := e.svc.cfg
	cfg.Env = "dev"
	cfg.EmailIn.Enabled, cfg.EmailIn.Host, cfg.EmailIn.Port, cfg.EmailIn.TLS = true, host, port, false
	cfg.EmailIn.User, cfg.EmailIn.Password = "username", "password"
	cfg.EmailIn.Mailbox, cfg.EmailIn.Tenant, cfg.EmailIn.PollEvery = "INBOX", "ei"+e.suffix, 0
	if err := e.svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.ticketCount() != 0 {
		t.Fatalf("invalid UTF-8 created %d tickets", e.ticketCount())
	}
	unseen := unseenBodies(t, ln.Addr().String())
	if len(unseen) != 1 || !strings.Contains(unseen[0], "broken charset") {
		t.Fatalf("unseen = %q, want the invalid UTF-8 message still unseen", unseen)
	}
}
