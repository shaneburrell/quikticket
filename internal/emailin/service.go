// Package emailin turns inbound e-mail into tickets: an IMAP poller, owned
// by the leader worker, that sweeps an UNSEEN mailbox and files each message
// as an incident under its sender. The Message-ID ledger makes every sweep
// idempotent — crash mid-poll and the next one re-reads the same messages but
// only the unseen ones create tickets — and poison messages are recorded as
// failed instead of wedging the queue.
package emailin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	imap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

const (
	maxPerSweep  = 50
	maxBodyRunes = 50000
	maxRawBytes  = 8 << 20
	imapTimeout  = 20 * time.Second
)

// errInvalidUTF8 means the message decoded to text that is still not UTF-8.
// The poller must leave it Unseen so the bytes are not silently dropped.
var errInvalidUTF8 = errors.New("emailin: invalid utf-8")

// errMessageTooLarge is a durable rejection: the ledger records it and the
// poller may mark the message Seen.
var errMessageTooLarge = errors.New("emailin: message exceeds size limit")

// Service is one mailbox's gateway. PollOnce is safe to call from the worker
// leadership loop on every tick; it self-throttles to cfg.EmailIn.PollEvery.
type Service struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	logger  *slog.Logger
	tickets *tickets.Service
	last    time.Time
	clk     clock.Clock

	// cmdTimeout overrides the IMAP dial and command deadline in tests.
	cmdTimeout time.Duration

	provMu   sync.Mutex
	provHits map[string][]time.Time

	// afterClaim is a test seam for the crash window between claiming a
	// Message-ID and creating its ticket. Production leaves it nil.
	afterClaim func() error
}

// New wires the gateway; tickets is the same service REST and MCP use, so an
// e-mailed ticket obeys identical routing, rules and authz.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, ticketSvc *tickets.Service) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, tickets: ticketSvc, clk: clock.Real{}, provHits: map[string][]time.Time{}}
}

func (s *Service) now() time.Time {
	if s.clk == nil {
		return time.Now().UTC()
	}
	return s.clk.Now()
}

func (s *Service) commandTimeout() time.Duration {
	if s.cmdTimeout > 0 {
		return s.cmdTimeout
	}
	return imapTimeout
}

func (s *Service) repo() *repo.EmailInRoutes { return repo.NewEmailIn(s.pool) }

// PollOnce sweeps the mailbox once. Disabled or misconfigured gateways say so
// once per poll window and do nothing.
func (s *Service) PollOnce(ctx context.Context) error {
	e := s.cfg.EmailIn
	if !e.Enabled {
		return nil
	}
	if s.now().Sub(s.last) < e.PollEvery {
		return nil
	}
	s.last = s.now()
	if e.Host == "" || e.User == "" || e.Password == "" {
		s.logger.Warn("emailin: enabled but host/user/password missing; skipping")
		return nil
	}
	if err := rejectPlainIMAP(s.cfg.Env, e.TLS, e.StartTLS); err != nil {
		return err
	}

	tenantID, err := s.repo().TenantBySlug(ctx, e.Tenant)
	if err != nil {
		return fmt.Errorf("emailin: tenant %q: %w", e.Tenant, err)
	}

	c, err := s.dialIMAP()
	if err != nil {
		return err
	}
	defer func() { _ = c.Logout() }()
	if err := c.Login(e.User, e.Password); err != nil {
		return fmt.Errorf("emailin: login: %w", err)
	}
	if _, err := c.Select(e.Mailbox, false); err != nil {
		return fmt.Errorf("emailin: select %s: %w", e.Mailbox, err)
	}

	crit := imap.NewSearchCriteria()
	crit.WithoutFlags = []string{imap.SeenFlag}
	uids, err := c.UidSearch(crit)
	if err != nil {
		return fmt.Errorf("emailin: search: %w", err)
	}
	if len(uids) == 0 {
		return nil
	}
	if len(uids) > maxPerSweep {
		uids = uids[:maxPerSweep]
	}
	s.logger.Info("emailin: sweeping unseen messages", "count", len(uids))

	for _, uid := range uids {
		raw, err := s.fetch(c, uid)
		if errors.Is(err, errMessageTooLarge) {
			s.logger.Error("emailin: message exceeds size limit", "uid", uid)
			if ierr := s.rejectLimited(ctx, tenantID, raw, uid, e.Mailbox, "message exceeds size limit"); ierr != nil && !seenAfterIngest(ierr) {
				s.logger.Error("emailin: oversized reject did not commit", "uid", uid, "err", ierr)
				continue
			}
			if err := s.markSeen(c, uid); err != nil {
				s.logger.Warn("emailin: mark seen failed (dedup ledger still holds)", "uid", uid, "err", err)
			}
			continue
		}
		if err != nil {
			s.logger.Error("emailin: fetch failed", "uid", uid, "err", err)
			continue
		}
		// Mark Seen only after a durable outcome. Ingest returns a ticket id
		// when one was created, and ("", nil) for a deliberate no-op (a true
		// autoreply, or a Message-ID already in the ledger). A poison message
		// returns an error only after its failed ledger row commits, and that
		// message may be marked Seen so it cannot stall the mailbox. Any other
		// error means the store write did not commit — leave the message
		// Unseen so a DB blip retries on the next sweep instead of dropping it.
		if _, err := s.Ingest(ctx, tenantID, raw, uid, e.Mailbox); err != nil {
			s.logger.Error("emailin: ingest failed", "uid", uid, "err", err)
			if !seenAfterIngest(err) {
				continue
			}
		}
		if err := s.markSeen(c, uid); err != nil {
			s.logger.Warn("emailin: mark seen failed (dedup ledger still holds)", "uid", uid, "err", err)
		}
	}
	return nil
}

// errFailureRecorded marks an Ingest error whose failed outcome was committed
// to the ledger. The poller may mark that message Seen. Any other error means
// the write did not commit and the message must stay Unseen.
var errFailureRecorded = errors.New("emailin: failure recorded in ledger")

// seenAfterIngest reports whether PollOnce may set \\Seen. Success (ticket
// created, or a deliberate empty-id no-op) and a committed poison-failure
// row are durable. A store error before that commit is not.
func seenAfterIngest(err error) bool {
	return err == nil || errors.Is(err, errFailureRecorded)
}

// fetch downloads one whole message (headers included) without touching its
// flags — PEEK keeps "unseen" authoritative for the next sweep.
func (s *Service) fetch(c *client.Client, uid uint32) ([]byte, error) {
	set := new(imap.SeqSet)
	set.AddNum(uid)
	ch := make(chan *imap.Message, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(set, []imap.FetchItem{imap.FetchItem("BODY.PEEK[]")}, ch)
	}()
	// Whichever lands first matters: a failed FETCH returns on done with no
	// message ever arriving, so a bare `<-ch` would hang the whole worker tick.
	var msg *imap.Message
	fetched := false
	select {
	case msg = <-ch:
		fetched = true
	case err := <-done:
		if err != nil {
			return nil, err
		}
	}
	if fetched {
		if err := <-done; err != nil {
			return nil, err
		}
	}
	if msg == nil {
		return nil, fmt.Errorf("emailin: no message for uid %d", uid)
	}
	body := msg.GetBody(&imap.BodySectionName{})
	if body == nil {
		return nil, fmt.Errorf("emailin: no body for uid %d", uid)
	}
	return readLimited(body, maxRawBytes)
}

// rejectPlainIMAP refuses a cleartext LOGIN outside dev. TLS or STARTTLS
// is required everywhere else. Dev may dial plaintext so local tests can
// speak IMAP without a certificate.
func rejectPlainIMAP(env string, implicitTLS, startTLS bool) error {
	if implicitTLS || startTLS {
		return nil
	}
	if env == "dev" {
		return nil
	}
	return fmt.Errorf("emailin: plaintext IMAP refused when QUIK_ENV=%s; set QUIK_EMAILIN_TLS or QUIK_EMAILIN_STARTTLS", env)
}

func (s *Service) dialIMAP() (*client.Client, error) {
	e := s.cfg.EmailIn
	budget := s.commandTimeout()
	dialer := &net.Dialer{Timeout: budget}
	addr := fmt.Sprintf("%s:%d", e.Host, e.Port)
	tlsCfg := &tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12}
	var (
		c   *client.Client
		err error
	)
	if e.TLS {
		c, err = client.DialWithDialerTLS(dialer, addr, tlsCfg)
	} else {
		c, err = client.DialWithDialer(dialer, addr)
	}
	if err != nil {
		return nil, fmt.Errorf("emailin: dial %s: %w", addr, err)
	}
	c.Timeout = budget
	if !e.TLS && e.StartTLS {
		if err := c.StartTLS(tlsCfg); err != nil {
			_ = c.Logout()
			return nil, fmt.Errorf("emailin: starttls: %w", err)
		}
	}
	return c, nil
}

func readLimited(r io.Reader, max int) ([]byte, error) {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > max {
				return buf[:max], errMessageTooLarge
			}
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (s *Service) markSeen(c *client.Client, uid uint32) error {
	set := new(imap.SeqSet)
	set.AddNum(uid)
	// Value must be []interface{} — a []string marshals to an empty list,
	// silently truncating the STORE command line (learned the hard way from
	// the wire trace: "UID STORE 7 +FLAGS.SILENT" with no list follows).
	return c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil)
}

// Ingest parses one raw RFC822 message and files it. It is exported within
// the package boundary (tests call it directly with a fake transport).
func (s *Service) Ingest(ctx context.Context, tenantID string, raw []byte, uid uint32, mailbox string) (string, error) {
	if len(raw) > maxRawBytes {
		return "", s.rejectLimited(ctx, tenantID, raw, uid, mailbox, "message exceeds size limit")
	}
	msg, err := parseMessage(raw)
	if errors.Is(err, errInvalidUTF8) || errors.Is(err, notify.ErrInvalidUTF8) {
		return "", errInvalidUTF8
	}
	if errors.Is(err, notify.ErrMIMELimit) {
		return "", s.rejectLimited(ctx, tenantID, raw, uid, mailbox, "mime limits exceeded")
	}
	if err != nil {
		return "", err
	}
	if msg.isAutoReply {
		// Vacation notices and other robots must never open tickets: our own
		// notification mail re-triggers the responder, forever. Not journaled
		// in the ledger either — loop noise has no business in the intake
		// journal; the poller just marks it seen.
		return "", nil
	}
	messageID := msg.messageID
	if messageID == "" {
		// No Message-ID is no identity: hash the bytes so a redelivery of
		// the same blob still dedups.
		sum := sha256.Sum256(raw)
		messageID = "sha256:" + hex.EncodeToString(sum[:])
	}

	var (
		ticketID   string
		ticketNo   string
		outcomeErr error
	)
	err = db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewEmailIn(q)
		id, dup, err := r.LedgerInsert(ctx, tenantID, messageID, msg.from, msg.subject, mailbox, int64(uid))
		if err != nil {
			return err
		}
		if dup {
			return nil
		}
		if s.afterClaim != nil {
			if err := s.afterClaim(); err != nil {
				return err
			}
		}

		// Durable poison outcomes commit with the claim. Store failures return
		// from the transaction and roll the claim back so the next sweep retries.
		recordFailure := func(op, why string) error {
			outcomeErr = s.recordFailure(ctx, r, id, op, why)
			if errors.Is(outcomeErr, errFailureRecorded) {
				return nil
			}
			return outcomeErr
		}
		if msg.from == "" && msg.replyToken == "" {
			return recordFailure(fmt.Sprintf("message %s has no sender", messageID), "no sender address")
		}

		var (
			userID, role string
			permissions  []string
			tokenTicket  string
		)
		if msg.replyToken != "" {
			var tid, uid string
			var ok bool
			tid, uid, ok, err = r.LookupReplyToken(ctx, tenantID, msg.replyToken)
			if err != nil {
				return err
			}
			if ok {
				tokenTicket = tid
				userID = uid
				role, permissions, err = r.MembershipAuthorization(ctx, tenantID, userID)
				if err != nil || role == "" {
					return s.recordQuarantine(ctx, r, id, "reply token is not an active member")
				}
			}
		}
		if userID == "" && notify.AuthFromTrusted(msg.authResults, s.authserv()) && msg.from != "" {
			userID, role, permissions, err = r.MemberByEmail(ctx, tenantID, msg.from)
			if err != nil {
				return err
			}
		}
		if userID == "" {
			if s.allowProvision(tenantID) && msg.from != "" {
				userID, err = r.EnsureRequester(ctx, tenantID, msg.from, msg.fromName)
				if err != nil {
					return recordFailure(fmt.Sprintf("ensure requester %q", msg.from), "requester: "+err.Error())
				}
				role, permissions, err = r.MembershipAuthorization(ctx, tenantID, userID)
				if err != nil {
					return err
				}
			} else {
				why := "untrusted sender"
				if msg.from == "" {
					why = "no sender address"
				}
				return s.recordQuarantine(ctx, r, id, why)
			}
		}
		if permissions == nil {
			permissions = []string{}
		}
		if tokenTicket != "" {
			target, err := r.FollowMerged(ctx, tenantID, tokenTicket)
			if err != nil {
				return err
			}
			if target != "" {
				msg.ticketRef = target
			}
		}
		name := msg.fromName
		if name == "" {
			name = msg.from
		}
		actor := tenant.Actor{UserID: userID, TenantID: tenantID, Role: role,
			Email: msg.from, Name: name, Via: "emailin"}
		identityGrant := authz.GrantFor(actor, permissions)
		threadCtx := authz.WithGrant(tenant.WithActor(ctx, actor), identityGrant)
		threadCtx = db.WithTenant(threadCtx, tenantID)

		createActor := actor
		createGrant := identityGrant
		if !createGrant.Allows(authz.TicketsCreate) {
			// Inbound mail is itself a requester create channel. Preserve the
			// sender's real authority for replies, but use requester capability
			// only for filing a new or follow-up ticket.
			createActor.Role = tenant.RoleRequester
			createGrant = authz.GrantFor(createActor, nil)
		}
		createCtx := authz.WithGrant(tenant.WithActor(ctx, createActor), createGrant)
		createCtx = db.WithTenant(createCtx, tenantID)

		var watcherIDs []string
		for _, ccAddr := range msg.cc {
			ccUID, _, _, err := r.MemberByEmail(ctx, tenantID, ccAddr)
			if err != nil {
				return err
			}
			if ccUID != "" && ccUID != userID {
				watcherIDs = append(watcherIDs, ccUID)
			}
		}

		// Reply threading: if the message references an existing ticket via
		// In-Reply-To, References, or [INC-123] in the subject, append as a
		// public comment (or reopen a closed ticket into a linked follow-up).
		if msg.ticketRef != "" {
			tRepo := repo.NewTickets(q)
			ownOnly := ""
			if tickets.OwnOnlyFor(actor, identityGrant) {
				ownOnly = userID
			}
			restricted := ""
			if !identityGrant.Allows(authz.RoutingManage) {
				restricted = userID
			}
			if existing, err := tRepo.GetTicketVisible(ctx, tenantID, msg.ticketRef, ownOnly, restricted); err == nil {
				participant, err := tRepo.IsTicketParticipant(ctx, tenantID, existing.ID, userID)
				if err != nil {
					return err
				}
				isRequester := existing.RequesterID != nil && *existing.RequesterID == userID
				isStaff := identityGrant.Allows(authz.TicketsAssign)
				// A reply token is the threading credential. After a merge it
				// still authorizes a comment on the surviving ticket.
				if !isRequester && !participant && !isStaff && tokenTicket == "" {
					// A guessed ticket number is not a threading credential. Treat
					// this as an unrelated inbound message and file a new ticket.
					goto createStandalone
				}
				for _, wid := range watcherIDs {
					_ = tRepo.WatchTicket(ctx, tenantID, existing.ID, wid)
				}
				if existing.StatusCategory != "closed" && existing.StatusCategory != "canceled" {
					if _, err := s.tickets.AddComment(threadCtx, existing.ID, msg.body, "public", "comment"); err != nil {
						return recordFailure("comment on ticket", err.Error())
					}
					for _, att := range msg.attachments {
						_, _ = s.tickets.PutAttachment(threadCtx, existing.ID, att.FileName, att.ContentType, bytes.NewReader(att.Data))
					}
					if err := r.LedgerResult(ctx, id, "created", existing.ID, ""); err != nil {
						return err
					}
					ticketID, ticketNo = existing.ID, existing.Number
					return nil
				}
				// Closed/canceled ticket: create a follow-up ticket and link it back.
				followup, err := s.tickets.Create(createCtx, tickets.CreateInput{
					Type:        existing.TypeName,
					Title:       titleOr(msg.subject),
					Description: msg.body,
					RequesterID: userID,
					Watchers:    watcherIDs,
					Source:      "email",
				})
				if err != nil {
					return recordFailure("create follow-up ticket", err.Error())
				}
				_ = tRepo.AddLink(ctx, tenantID, followup.ID, existing.ID, "related_to", userID)
				for _, att := range msg.attachments {
					_, _ = s.tickets.PutAttachment(createCtx, followup.ID, att.FileName, att.ContentType, bytes.NewReader(att.Data))
				}
				if err := r.LedgerResult(ctx, id, "created", followup.ID, ""); err != nil {
					return err
				}
				ticketID, ticketNo = followup.ID, followup.Number
				return nil
			}
		}

	createStandalone:
		tkt, err := s.tickets.Create(createCtx, tickets.CreateInput{
			Type:        "incident",
			Title:       titleOr(msg.subject),
			Description: msg.body,
			RequesterID: userID,
			Watchers:    watcherIDs,
			Source:      "email", // the column has reserved this value since day 3
		})
		if err != nil {
			return recordFailure("create ticket", err.Error())
		}
		for _, att := range msg.attachments {
			_, _ = s.tickets.PutAttachment(createCtx, tkt.ID, att.FileName, att.ContentType, bytes.NewReader(att.Data))
		}
		if err := r.LedgerResult(ctx, id, "created", tkt.ID, ""); err != nil {
			return err
		}
		ticketID, ticketNo = tkt.ID, tkt.Number
		return nil
	})
	if err != nil {
		return "", err
	}
	if outcomeErr != nil {
		return "", outcomeErr
	}
	if ticketID != "" {
		s.logger.Info("emailin: ticket created from mail", "ticket", ticketNo, "from", msg.from)
	}
	return ticketID, nil
}

// ListIngestions answers "where did that mail go?" — the newest ledger rows
// with the ticket each became. Gated tickets:read_all: senders and subjects
// are user data, so this is staff eyes only, REST and MCP alike.
func (s *Service) ListIngestions(ctx context.Context, limit int) ([]repo.EmailIngestion, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("emailin: no actor on context: %w", authz.ErrDenied{})
	}
	if err := authz.Require(ctx, authz.TicketsReadAll); err != nil {
		return nil, err
	}
	return repo.NewEmailIn(s.pool).ListEmailIngestions(ctx, a.TenantID, limit)
}

// recordFailure stages status=failed for a poison message. Ingest exposes the
// errFailureRecorded marker only after the surrounding transaction commits,
// so the poller can distinguish a durable failure from a store blip that must
// stay Unseen.
func (s *Service) recordQuarantine(ctx context.Context, r *repo.EmailInRoutes, id, why string) error {
	if err := r.LedgerResult(ctx, id, "quarantined", "", why); err != nil {
		return err
	}
	return nil
}

func (s *Service) rejectLimited(ctx context.Context, tenantID string, raw []byte, uid uint32, mailbox, why string) error {
	sum := sha256.Sum256(raw)
	messageID := "sha256:" + hex.EncodeToString(sum[:])
	var outcome error
	err := db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewEmailIn(q)
		id, dup, err := r.LedgerInsert(ctx, tenantID, messageID, "", "(rejected)", mailbox, int64(uid))
		if err != nil {
			return err
		}
		if dup {
			outcome = fmt.Errorf("emailin: %s: %w", why, errFailureRecorded)
			return nil
		}
		outcome = s.recordFailure(ctx, r, id, why, why)
		if errors.Is(outcome, errFailureRecorded) {
			return nil
		}
		return outcome
	})
	if err != nil {
		return err
	}
	if outcome != nil {
		return outcome
	}
	return fmt.Errorf("emailin: %s: %w", why, errFailureRecorded)
}

func (s *Service) authserv() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.EmailIn.AuthservID
}

// allowProvision is the narrow, off-by-default path that still creates
// password-less requesters. It is capped per tenant per hour.
func (s *Service) allowProvision(tenantID string) bool {
	if s.cfg == nil || !s.cfg.EmailIn.AutoProvision {
		return false
	}
	limit := s.cfg.EmailIn.ProvisionPerHour
	if limit <= 0 {
		return false
	}
	now := s.now()
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if s.provHits == nil {
		s.provHits = map[string][]time.Time{}
	}
	window := now.Add(-time.Hour)
	kept := s.provHits[tenantID][:0]
	for _, t := range s.provHits[tenantID] {
		if t.After(window) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		s.provHits[tenantID] = kept
		return false
	}
	s.provHits[tenantID] = append(kept, now)
	return true
}

func (s *Service) recordFailure(ctx context.Context, r *repo.EmailInRoutes, id, op, why string) error {
	if err := r.LedgerResult(ctx, id, "failed", "", why); err != nil {
		return fmt.Errorf("emailin: %s: %w", op, err)
	}
	return fmt.Errorf("emailin: %s: %s: %w", op, why, errFailureRecorded)
}

func titleOr(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return "(no subject)"
	}
	return notify.TruncateRunes(subject, 200)
}

// --- message parsing ----------------------------------------------------------

type parsedMail struct {
	messageID   string
	from        string // lower-cased address
	fromName    string
	cc          []string
	subject     string
	body        string
	ticketRef   string
	replyToken  string
	authResults string
	attachments []notify.InboundAttachment
	isAutoReply bool
}

// parseMessage reuses the notify package's RFC-822 parser (same one the REST
// inbound stub is tested against: multipart preference, HTML fallback, CTE
// decoding, RFC 2047 subjects) — one MIME stack in the codebase, not two.
// The gateway is deliberately more forgiving than the parser's contract:
// subjectless or bodyless mail still becomes a ticket with a placeholder,
// and a blob that is not mail at all is filed verbatim rather than dropped.
func parseMessage(raw []byte) (parsedMail, error) {
	in, err := notify.ParseInbound(raw)
	switch {
	case errors.Is(err, notify.ErrInvalidUTF8):
		return parsedMail{}, errInvalidUTF8
	case errors.Is(err, notify.ErrMIMELimit):
		return parsedMail{}, err
	case err == nil:
		pm := mailFromInbound(in)
		if !utf8.ValidString(pm.subject) || !utf8.ValidString(pm.body) {
			return parsedMail{}, errInvalidUTF8
		}
		return pm, nil
	case errors.Is(err, notify.ErrNoSubject), errors.Is(err, notify.ErrNoBody):
		if strings.TrimSpace(in.Body) == "" {
			in.Body = "(no text content)"
		}
		pm := mailFromInbound(in)
		if !utf8.ValidString(pm.subject) || !utf8.ValidString(pm.body) {
			return parsedMail{}, errInvalidUTF8
		}
		return pm, nil
	default:
		// Not headers we can read at all: file the bytes so a weird
		// client's mail still lands somewhere instead of vanishing.
		// Invalid UTF-8 in a real message is handled above; this path is
		// only for blobs that are not mail.
		return parsedMail{
			subject: "(unreadable message)",
			body:    capBody(string(raw)),
		}, nil
	}
}

func mailFromInbound(in notify.Inbound) parsedMail {
	return parsedMail{
		messageID: in.MessageID, from: in.From, fromName: in.FromName, cc: in.CC,
		subject: in.Subject, body: capBody(in.Body), ticketRef: in.TicketRef,
		replyToken: in.ReplyToken, authResults: in.AuthResults,
		attachments: in.Attachments, isAutoReply: in.IsAutoReply,
	}
}

func capBody(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxBodyRunes {
		return s
	}
	return notify.TruncateRunes(s, maxBodyRunes) + "\n…[truncated]"
}
