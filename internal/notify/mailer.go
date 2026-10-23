package notify

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// Mailer sends plain-text notification email through the configured SMTP relay.
// Port 587 (and anything other than 465) speaks SMTP and upgrades with
// STARTTLS when the server advertises it. Port 465 is implicit TLS, which
// managed relays still require. Dial and the SMTP conversation share
// webhookTimeout so a stalled relay returns an error instead of holding the
// worker goroutine that owns leadership.
type Mailer struct {
	host, port, user, pass, from string
	ehlo                         string
	allowPlain                   bool
	timeout                      time.Duration
}

// NewMailer reads SMTP settings from config.
func NewMailer(cfg *config.Config) *Mailer {
	return &Mailer{
		host:       cfg.SMTP.Host,
		port:       fmt.Sprint(cfg.SMTP.Port),
		user:       cfg.SMTP.Username,
		pass:       cfg.SMTP.Password,
		from:       cfg.SMTP.From,
		ehlo:       cfg.SMTP.EHLOHost,
		allowPlain: cfg.Env == "dev" && cfg.SMTP.AllowPlaintext,
		timeout:    webhookTimeout,
	}
}

// ehloName is the EHLO argument. A configured hostname wins. The literal
// "localhost" is never announced, including when the configured value is that
// string or the From domain is localhost.
func (m *Mailer) ehloName() string {
	h := strings.TrimSpace(m.ehlo)
	if h != "" && !strings.EqualFold(h, "localhost") && rejectCRLF(h) == nil {
		return h
	}
	if at := strings.LastIndexByte(m.from, '@'); at >= 0 && at+1 < len(m.from) {
		d := strings.Trim(m.from[at+1:], " >")
		if d != "" && !strings.EqualFold(d, "localhost") && rejectCRLF(d) == nil {
			return d
		}
	}
	return "quikticket"
}

func (m *Mailer) attemptBudget() time.Duration {
	if m.timeout > 0 {
		return m.timeout
	}
	return webhookTimeout
}

// Configured reports whether email can actually be sent. Callers mark deliveries
// 'skipped' instead of pretending — an honest audit beats a silently empty inbox.
func (m *Mailer) Configured() bool { return m.host != "" }

// Send delivers one message. Target is an address; subject/body are plain text.
// net/smtp.SendMail cannot take a deadline, so the dial and the conversation
// run on a connection whose deadline is attemptBudget (webhookTimeout unless
// a test shortens it). A timeout returns the error; DeliverOnce then parks
// the row with the usual FinishEmail backoff.
// OutboundOptions carries optional RFC 5322 threading headers so email
// clients group ticket updates into one thread and inbound replies can be
// matched back to the originating ticket.
type OutboundOptions struct {
	MessageID  string
	InReplyTo  string
	References string
	ReplyTo    string
}

func (m *Mailer) Send(target, subject, body string, opts ...OutboundOptions) error {
	if err := rejectCRLF(m.from); err != nil {
		return err
	}
	if err := rejectCRLF(target); err != nil {
		return err
	}
	var opt OutboundOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	msg := buildMessage(m.from, target, subject, body, opt)
	addr := m.host + ":" + m.port
	if m.port == "465" {
		return m.sendImplicitTLS(addr, target, msg)
	}
	return m.sendSTARTTLS(addr, target, msg)
}

func rejectCRLF(s string) error {
	if strings.ContainsAny(s, "\n\r") {
		return errors.New("smtp: A line must not contain CR or LF")
	}
	return nil
}

// dial opens the relay and bounds both the TCP (and TLS, for 465) handshake
// and every later read/write by one absolute deadline.
func (m *Mailer) dial(addr string, implicitTLS bool) (net.Conn, error) {
	budget := m.attemptBudget()
	deadline := time.Now().Add(budget)
	dialer := &net.Dialer{Timeout: budget, Deadline: deadline}
	var (
		conn net.Conn
		err  error
	)
	if implicitTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: m.host})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// sendSTARTTLS is the port-587 path. The message is sent only after STARTTLS.
// A server that does not advertise STARTTLS is refused, unless the dev-only
// plaintext flag was set on the mailer.
func (m *Mailer) sendSTARTTLS(addr, target, msg string) error {
	conn, err := m.dial(addr, false)
	if err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		return err // NewClient closes conn when the greeting fails
	}
	return m.deliver(client, target, msg, true)
}

func (m *Mailer) sendImplicitTLS(addr, target, msg string) error {
	conn, err := m.dial(addr, true)
	if err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		return err
	}
	return m.deliver(client, target, msg, false)
}

func (m *Mailer) deliver(client *smtp.Client, target, msg string, startTLS bool) error {
	defer client.Close()
	if err := client.Hello(m.ehloName()); err != nil {
		return err
	}
	if startTLS {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			if !m.allowPlain {
				return errors.New("smtp: STARTTLS not advertised; refusing cleartext")
			}
		} else if err := client.StartTLS(&tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if m.user != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return errors.New("smtp: server doesn't support AUTH")
		}
		if err := client.Auth(smtp.PlainAuth("", m.user, m.pass, m.host)); err != nil {
			return err
		}
	}
	if err := client.Mail(m.from); err != nil {
		return err
	}
	if err := client.Rcpt(target); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// ThreadMessageID builds a deterministic RFC 5322 Message-ID for a ticket's
// root notification thread so replies carry a stable In-Reply-To/References.
func ThreadMessageID(ticketNumber, from string) string {
	domain := "quikticket.local"
	if at := strings.LastIndexByte(from, '@'); at >= 0 && at+1 < len(from) {
		d := strings.TrimRight(from[at+1:], "> ")
		if d != "" {
			domain = d
		}
	}
	cleanNum := strings.ToLower(strings.TrimSpace(ticketNumber))
	if cleanNum == "" {
		cleanNum = "notice"
	}
	return fmt.Sprintf("<ticket-%s@%s>", cleanNum, domain)
}

func buildMessage(from, to, subject, body string, opt ...OutboundOptions) string {
	var o OutboundOptions
	if len(opt) > 0 {
		o = opt[0]
	}
	subject = encodeSubject(subject)
	if o.MessageID == "" || rejectCRLF(o.MessageID) != nil {
		o.MessageID = randomMessageID(from)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "From: %s\r\nTo: %s\r\nSubject: %s\r\n", from, to, subject)
	fmt.Fprintf(&sb, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&sb, "Message-ID: %s\r\n", o.MessageID)
	sb.WriteString("MIME-Version: 1.0\r\n")
	if o.InReplyTo != "" && rejectCRLF(o.InReplyTo) == nil {
		fmt.Fprintf(&sb, "In-Reply-To: %s\r\n", o.InReplyTo)
	}
	if o.References != "" && rejectCRLF(o.References) == nil {
		fmt.Fprintf(&sb, "References: %s\r\n", o.References)
	}
	if o.ReplyTo != "" && rejectCRLF(o.ReplyTo) == nil {
		fmt.Fprintf(&sb, "Reply-To: %s\r\n", o.ReplyTo)
	}
	if to != "" && strings.Contains(to, "@") && rejectCRLF(to) == nil {
		fmt.Fprintf(&sb, "List-Unsubscribe: <mailto:%s>\r\n", to)
	}
	// RFC 3834 citizenship: these are automated notices, and receivers'
	// vacation responders must not bounce them back into our inbound gate.
	sb.WriteString("Auto-Submitted: auto-replied\r\nPrecedence: bulk\r\nX-Auto-Response-Suppress: All\r\n")
	sb.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	sb.WriteString(body)
	sb.WriteString("\r\n-- \r\nsent by quikticket\r\n")
	return sb.String()
}

func encodeSubject(subject string) string {
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	if subject == "" || isASCII(subject) {
		return subject
	}
	return mime.BEncoding.Encode("utf-8", subject)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func randomMessageID(from string) string {
	domain := "quikticket.local"
	if at := strings.LastIndexByte(from, '@'); at >= 0 && at+1 < len(from) {
		d := strings.Trim(from[at+1:], " >")
		if d != "" && !strings.EqualFold(d, "localhost") && rejectCRLF(d) == nil {
			domain = d
		}
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("<qt-%d@%s>", time.Now().UnixNano(), domain)
	}
	return fmt.Sprintf("<qt-%s@%s>", hex.EncodeToString(b[:]), domain)
}

// PlusAddress builds local+token@domain from an SMTP From address so a
// reply lands in the same mailbox and carries the reply token.
func PlusAddress(from, token string) string {
	token = strings.ToLower(strings.TrimSpace(token))
	if token == "" || rejectCRLF(token) != nil || rejectCRLF(from) != nil {
		return ""
	}
	addr := strings.TrimSpace(from)
	display := ""
	if parsed, err := mail.ParseAddress(addr); err == nil && parsed.Address != "" {
		addr = parsed.Address
		display = parsed.Name
	}
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || local == "" || domain == "" {
		return ""
	}
	if i := strings.IndexByte(local, '+'); i >= 0 {
		local = local[:i]
	}
	out := local + "+" + token + "@" + domain
	if display != "" {
		return (&mail.Address{Name: display, Address: out}).String()
	}
	return out
}

// WebhookSender POSTs deliveries with an HMAC signature so receivers can verify
// authenticity without trusting transport alone: X-Quik-Signature: sha256=<hex>.
type WebhookSender struct {
	http *http.Client
}

// NewWebhookSender builds the delivery client. Unless allowPrivate is set
// (development), deliveries route through the SSRF-guarded transport so a
// tenant cannot point a webhook at cloud metadata or internal networks.
func NewWebhookSender(allowPrivate bool) *WebhookSender {
	return &WebhookSender{http: ssrfGuardedClient(allowPrivate)}
}

// Post delivers one queued webhook attempt and reports the HTTP status (0 when
// the request never completed).
func (ws *WebhookSender) Post(ctx context.Context, w repo.WebhookDelivery) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, strings.NewReader(string(w.Payload)))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "quikticket-webhook/1")
	req.Header.Set("X-Quik-Event", w.EventType)
	if w.ID != "" {
		req.Header.Set("X-Quik-Delivery", w.ID)
		req.Header.Set("Idempotency-Key", w.ID)
	}
	if w.Secret != "" {
		mac := hmac.New(sha256.New, []byte(w.Secret))
		mac.Write(w.Payload)
		req.Header.Set("X-Quik-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := ws.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
