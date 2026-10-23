package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// Consumer is the worker-side engine: outbox → fan-out, and queued deliveries →
// SMTP/webhooks. Exactly one worker holds leadership (advisory lock), so no two
// replicas fan the same event out; delivery claims use SKIP LOCKED regardless.
type Consumer struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	log    *slog.Logger
	mailer *Mailer
	sender *WebhookSender
	clk    clock.Clock

	breakMu   sync.Mutex
	breakFail map[string]int
	breakOpen map[string]time.Time
}

// NewConsumer wires the worker jobs.
func NewConsumer(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Consumer {
	return &Consumer{
		cfg:       cfg,
		pool:      pool,
		log:       logger.With("component", "notify-consumer"),
		mailer:    NewMailer(cfg),
		sender:    NewWebhookSender(cfg.Notify.AllowPrivateWebhooks),
		clk:       clock.Real{},
		breakFail: map[string]int{},
		breakOpen: map[string]time.Time{},
	}
}

// WithClock overrides the consumer clock for deterministic tests.
func (c *Consumer) WithClock(clk clock.Clock) *Consumer {
	if clk != nil {
		c.clk = clk
	}
	return c
}

func (c *Consumer) occurredAt(ev repo.ClaimedEvent) time.Time {
	if !ev.CreatedAt.IsZero() {
		return ev.CreatedAt.UTC()
	}
	return c.clk.Now().UTC()
}

// maxAttempts bounds retries for one row so a poisoned event drains instead of
// clogging the queue forever.
const maxAttempts = 12

// backoff grows exponentially per attempt, capped so retries stay useful.
func backoff(attempt int) time.Duration {
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<attempt) * 30 * time.Second
}

// ConsumeOnce claims a batch of outbox events and fans each one out.
func (c *Consumer) ConsumeOnce(ctx context.Context) error {
	events, err := repo.NewNotify(c.pool).ClaimOutbox(ctx, c.cfg.Worker.BatchSize)
	if err != nil {
		return fmt.Errorf("notify: claim outbox: %w", err)
	}
	for _, ev := range events {
		err := db.RunInTx(ctx, c.pool, func(q db.Querier) error {
			if err := c.fanout(ctx, q, ev); err != nil {
				return err
			}
			// Clear the outbox row in the same tx as the fan-out. Marking it
			// afterwards in a second tx could fail *after* the notifications
			// committed — the next pass would then tell everyone twice.
			return repo.NewNotify(q).FinishOutbox(ctx, ev.ID, 0, false, "")
		})
		n := repo.NewNotify(c.pool)
		switch {
		case err == nil:
		case ev.Attempts >= maxAttempts:
			c.log.Error("outbox event exhausted retries", "id", ev.ID, "type", ev.EventType, "err", err)
			_ = n.FinishOutbox(ctx, ev.ID, 0, true, err.Error())
		default:
			c.log.Warn("fan-out failed, retrying", "id", ev.ID, "type", ev.EventType, "attempt", ev.Attempts, "err", err)
			_ = n.FinishOutbox(ctx, ev.ID, backoff(ev.Attempts), false, err.Error())
		}
	}
	return nil
}

// fanout turns one domain event into per-recipient inbox rows + channel deliveries.
// It runs inside a transaction: recipients either all learn about the event or none
// do, and the outbox row only clears when the whole fan-out committed.
func (c *Consumer) fanout(ctx context.Context, q db.Querier, ev repo.ClaimedEvent) error {
	if strings.HasPrefix(ev.EventType, "sla.") {
		return c.fanoutSLA(ctx, q, ev)
	}
	if strings.HasPrefix(ev.EventType, "change.") || strings.HasPrefix(ev.EventType, "approval.") {
		return c.fanoutChange(ctx, q, ev)
	}
	if strings.HasPrefix(ev.EventType, "catalog.") {
		return c.fanoutCatalog(ctx, q, ev)
	}
	if strings.HasPrefix(ev.EventType, "problem.") || strings.HasPrefix(ev.EventType, "incident.") {
		return c.fanoutProblem(ctx, q, ev)
	}
	if !strings.HasPrefix(ev.EventType, "ticket.") {
		return nil // not our domain; mark processed
	}
	tickets := repo.NewTickets(q)
	nn := repo.NewNotify(q)

	tkt, err := tickets.GetTicket(ctx, ev.TenantID, ev.AggregateID, "")
	if err != nil {
		if errors.Is(err, repo.ErrTicketNotFound) {
			// Deleted (or already gone) tickets still have a payload. Deliver
			// webhooks from that payload; there is no row left to read.
			return c.deliverTicketWebhooks(ctx, nn, ev, repo.Ticket{}, true, chatCard{})
		}
		return err
	}
	var payload struct {
		Actor      string   `json:"actor"`
		Visibility string   `json:"visibility"`
		Label      string   `json:"label"`
		Fields     []string `json:"fields"`
		AssigneeID string   `json:"assignee_id"`
	}
	_ = json.Unmarshal(ev.Payload, &payload)

	actorName := ""
	if payload.Actor != "" {
		actorName, _ = tickets.UserIDInTenant(ctx, ev.TenantID, payload.Actor)
	}
	base := Data{
		Number:    tkt.Number,
		Title:     tkt.Title,
		Type:      tkt.TypeName,
		Status:    tkt.Status,
		ActorName: actorName,
		Link:      c.cfg.Notify.BaseURL + "/tickets/" + tkt.Number,
	}

	participants, err := tickets.ListParticipants(ctx, ev.TenantID, tkt.ID)
	if err != nil {
		return err
	}

	// recipients keyed by user id: first message wins, so one event never double-tells.
	type recipient struct {
		userID, kind, title, body, link string
	}
	seen := map[string]recipient{}
	add := func(userID, kind, detail string) {
		if userID == "" || userID == payload.Actor {
			return // never notify the person who did the thing
		}
		if _, done := seen[userID]; done {
			return
		}
		d := base
		d.Detail = detail
		title, body := render(kind, d)
		seen[userID] = recipient{userID: userID, kind: kind, title: title, body: body, link: base.Link}
	}

	assignee, requester := "", ""
	if tkt.AssigneeID != nil {
		assignee = *tkt.AssigneeID
	}
	if tkt.RequesterID != nil {
		requester = *tkt.RequesterID
	}

	switch ev.EventType {
	case "ticket.created":
		add(requester, "ticket_created", "opened your request")
		// Notify the assignee *as the event recorded them*, not whoever
		// holds the slot now: a create-then-assign burst lands both events
		// in one batch, and re-reading current state made the created
		// event double-ping the person the update event also announced
		// (measured: two identical "Assigned to you" rows per assignment).
		add(payload.AssigneeID, "ticket_assigned", string(tkt.Priority))
		for _, p := range participants {
			if p.Role == "watcher" || p.Role == "participant" {
				add(p.UserID, "ticket_watched", "activity on")
			}
		}
	case "ticket.updated":
		for _, f := range payload.Fields {
			switch f {
			case "assignee_id":
				add(payload.AssigneeID, "ticket_assigned", string(tkt.Priority))
			case "priority":
				add(requester, "ticket_priority", string(tkt.Priority))
			}
		}
	case "ticket.transitioned":
		detail := "moved to " + payload.Label
		add(requester, "ticket_transitioned", detail)
		add(assignee, "ticket_transitioned", detail)
		for _, p := range participants {
			if p.Role == "watcher" || p.Role == "participant" {
				add(p.UserID, "ticket_transitioned", detail)
			}
		}
	case "ticket.commented":
		if payload.Visibility != "internal" {
			add(requester, "ticket_commented", "replied on")
			add(assignee, "ticket_commented", "replied on")
			for _, p := range participants {
				if p.Role == "watcher" {
					add(p.UserID, "ticket_commented", "replied on")
				}
			}
		}
	default:
		// linked, merged, time_logged, deleted: no inbox copy. Webhooks
		// below still deliver every event that carries a payload.
	}

	loc := c.digestLoc(ctx, nn, ev.TenantID)
	for _, r := range seen {
		prefs, err := nn.GetPrefs(ctx, ev.TenantID, r.userID)
		if err != nil {
			return err
		}
		var notifID string
		if deliverInApp(prefs, r.kind) {
			notifID, err = nn.InsertNotification(ctx, ev.TenantID, r.userID, r.kind, r.title, r.body, r.link, tkt.ID)
			if err != nil {
				return err
			}
		}
		if deliverEmail(prefs, r.kind) {
			email, err := nn.EmailOf(ctx, r.userID)
			if err != nil || email == "" {
				continue // user has no reachable address; skip the channel only
			}
			channel, when := c.emailSchedule(prefs, loc)
			if err := nn.QueueEmail(ctx, ev.TenantID, notifID, r.userID, channel,
				r.kind, r.title, r.body, r.link, email, when); err != nil {
				return err
			}
		}
	}

	var chat chatCard
	for _, r := range seen {
		chat = chatCard{title: r.title, body: r.body, link: r.link}
		break
	}
	return c.deliverTicketWebhooks(ctx, nn, ev, tkt, false, chat)
}

// deliverTicketWebhooks queues one signed POST per subscribed endpoint.
// fromPayload is set when the ticket row is gone (ticket.deleted): number
// and title come from the event payload, and the aggregate id is the ticket.
func (c *Consumer) deliverTicketWebhooks(ctx context.Context, nn *repo.Notify, ev repo.ClaimedEvent, tkt repo.Ticket, fromPayload bool, chat chatCard) error {
	if len(bytesTrim(ev.Payload)) == 0 || string(ev.Payload) == "null" {
		return nil
	}
	endpoints, err := nn.ActiveEndpointsFor(ctx, ev.TenantID, ev.EventType)
	if err != nil {
		return err
	}
	if len(endpoints) == 0 {
		return nil
	}
	number, id := tkt.Number, tkt.ID
	var actor string
	var p struct {
		Number string `json:"number"`
		Actor  string `json:"actor"`
	}
	_ = json.Unmarshal(ev.Payload, &p)
	actor = p.Actor
	if fromPayload || number == "" {
		if number == "" {
			number = p.Number
		}
		if id == "" {
			id = ev.AggregateID
		}
	}
	body, err := json.Marshal(map[string]any{
		"event":         ev.EventType,
		"event_id":      ev.ID,
		"tenant_id":     ev.TenantID,
		"ticket_id":     id,
		"ticket_number": number,
		"actor":         actor,
		"occurred_at":   c.occurredAt(ev),
		"data":          json.RawMessage(ev.Payload),
	})
	if err != nil {
		return err
	}
	for _, ep := range endpoints {
		b := body
		if card, ok := chat.payload(ep.Platform); ok {
			b = card
		}
		if err := nn.QueueWebhook(ctx, ev.TenantID, ep.ID, ev.EventType, b); err != nil {
			return err
		}
	}
	return nil
}

func bytesTrim(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// emailSchedule maps prefs to (channel, when): instant vs the daily digest, with
// quiet hours pushing "when" past the sleep window. loc is the tenant zone;
// a nil loc means the zone was missing or invalid and the digest hour is UTC.
func (c *Consumer) emailSchedule(prefs repo.Prefs, loc *time.Location) (string, time.Time) {
	now := c.clk.Now()
	if prefs.Digest == "daily" {
		if loc == nil {
			c.log.Info("notify: tenant timezone not stored or invalid; digest hour is UTC")
			loc = time.UTC
		}
		return "email_digest", NextDigestIn(now, c.cfg.Notify.DigestHour, loc)
	}
	if q, err := parseQuiet(prefs.QuietHours); err == nil && q.InQuiet(now) {
		return "email", q.NextActive(now)
	}
	return "email", now
}

// DeliverOnce sends due email rows and due webhooks, with exponential backoff on
// failure and a dead state so one unreachable endpoint cannot hold the line open.
func (c *Consumer) DeliverOnce(ctx context.Context) error {
	nn := repo.NewNotify(c.pool)

	emails, err := nn.ClaimEmails(ctx, c.cfg.Worker.BatchSize)
	if err != nil {
		return err
	}
	// Digests group by user so "daily" means one email per person, not twelve.
	digests := map[string][]repo.Delivery{}
	var deliverErr error
	for _, d := range emails {
		if d.Channel == "email_digest" {
			digests[d.UserID] = append(digests[d.UserID], d)
			continue
		}
		deliverErr = errors.Join(deliverErr, c.sendEmail(ctx, nn, d))
	}
	for _, items := range digests {
		deliverErr = errors.Join(deliverErr, c.sendDigest(ctx, nn, items))
	}

	hooks, err := nn.ClaimWebhooks(ctx, c.cfg.Worker.BatchSize)
	if err != nil {
		return err
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		hookErr error
	)
	note := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		hookErr = errors.Join(hookErr, err)
		mu.Unlock()
	}
	sem := make(chan struct{}, webhookParallel)
	for _, w := range hooks {
		if c.endpointBlocked(w.EndpointID, c.clk.Now()) {
			next := c.clk.Now().Add(breakerCooldown)
			note(c.finishWebhook(ctx, nn, w.ID, "pending", "endpoint breaker open", 0, &next))
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(w repo.WebhookDelivery) {
			defer wg.Done()
			defer func() { <-sem }()
			code, sendErr := c.sender.Post(ctx, w)
			now := c.clk.Now()
			switch {
			case sendErr == nil && code < 300:
				c.noteEndpoint(w.EndpointID, true, now)
				note(c.finishWebhook(ctx, nn, w.ID, "sent", "", code, nil))
				if err := nn.MarkEndpointResult(ctx, w.EndpointID, true, ""); err != nil {
					c.log.Error("notify: mark endpoint success failed", "endpoint", w.EndpointID, "err", err)
				}
			case w.Attempts >= maxAttempts:
				c.noteEndpoint(w.EndpointID, false, now)
				note(c.finishWebhook(ctx, nn, w.ID, "dead", sendErrSafe(sendErr), code, nil))
				if err := nn.MarkEndpointResult(ctx, w.EndpointID, false, sendErrSafe(sendErr)); err != nil {
					c.log.Error("notify: mark endpoint failure failed", "endpoint", w.EndpointID, "err", err)
				}
			default:
				c.noteEndpoint(w.EndpointID, false, now)
				next := now.Add(backoff(w.Attempts))
				note(c.finishWebhook(ctx, nn, w.ID, "pending", sendErrSafe(sendErr), code, &next))
				if err := nn.MarkEndpointResult(ctx, w.EndpointID, false, sendErrSafe(sendErr)); err != nil {
					c.log.Error("notify: mark endpoint failure failed", "endpoint", w.EndpointID, "err", err)
				}
			}
		}(w)
	}
	wg.Wait()
	return errors.Join(deliverErr, hookErr)
}

const (
	webhookParallel  = 4
	breakerThreshold = 3
	breakerCooldown  = 2 * time.Minute
)

func (c *Consumer) endpointBlocked(id string, now time.Time) bool {
	c.breakMu.Lock()
	defer c.breakMu.Unlock()
	until, ok := c.breakOpen[id]
	return ok && now.Before(until)
}

func (c *Consumer) noteEndpoint(id string, ok bool, now time.Time) {
	c.breakMu.Lock()
	defer c.breakMu.Unlock()
	if c.breakFail == nil {
		c.breakFail = map[string]int{}
	}
	if c.breakOpen == nil {
		c.breakOpen = map[string]time.Time{}
	}
	if ok {
		delete(c.breakFail, id)
		delete(c.breakOpen, id)
		return
	}
	c.breakFail[id]++
	if c.breakFail[id] >= breakerThreshold {
		c.breakOpen[id] = now.Add(breakerCooldown)
	}
}

func (c *Consumer) finishEmail(ctx context.Context, nn *repo.Notify, id, status, errmsg string, next *time.Time) error {
	if err := nn.FinishEmail(ctx, id, status, errmsg, next); err != nil {
		c.log.Error("notify: finish email failed; retrying", "id", id, "status", status, "err", err)
		if err2 := nn.FinishEmail(ctx, id, status, errmsg, next); err2 != nil {
			c.log.Error("notify: finish email retry failed", "id", id, "err", err2)
			return err2
		}
	}
	return nil
}

func (c *Consumer) finishWebhook(ctx context.Context, nn *repo.Notify, id, status, errmsg string, code int, next *time.Time) error {
	if err := nn.FinishWebhook(ctx, id, status, errmsg, code, next); err != nil {
		c.log.Error("notify: finish webhook failed; retrying", "id", id, "status", status, "err", err)
		if err2 := nn.FinishWebhook(ctx, id, status, errmsg, code, next); err2 != nil {
			c.log.Error("notify: finish webhook retry failed", "id", id, "err", err2)
			return err2
		}
	}
	return nil
}

func (c *Consumer) sendEmail(ctx context.Context, nn *repo.Notify, d repo.Delivery) error {
	if !c.mailer.Configured() {
		return c.finishEmail(ctx, nn, d.ID, "skipped", "smtp not configured", nil)
	}
	var opt OutboundOptions
	if ref := ticketRefFromLink(d.Link); ref != "" {
		rootID := ThreadMessageID(ref, c.cfg.SMTP.From)
		if d.Kind == "ticket_created" {
			opt.MessageID = rootID
		} else {
			opt.MessageID = ThreadMessageID(ref+"-"+d.ID, c.cfg.SMTP.From)
			opt.InReplyTo = rootID
			opt.References = rootID
		}
		opt.ReplyTo = c.replyToFor(ctx, d, ref)
	}
	if err := c.mailer.Send(d.Target, d.Title, d.Body, opt); err != nil {
		if d.Attempts >= maxAttempts {
			return c.finishEmail(ctx, nn, d.ID, "dead", err.Error(), nil)
		}
		next := c.clk.Now().Add(backoff(d.Attempts))
		return c.finishEmail(ctx, nn, d.ID, "pending", err.Error(), &next)
	}
	return c.finishEmail(ctx, nn, d.ID, "sent", "", nil)
}

func (c *Consumer) replyToFor(ctx context.Context, d repo.Delivery, ref string) string {
	if d.TenantID == "" || d.UserID == "" || ref == "" {
		return ""
	}
	fresh, err := newReplyToken()
	if err != nil {
		c.log.Error("notify: reply token", "err", err)
		return ""
	}
	var token string
	err = db.RunInTenantTx(ctx, c.pool, d.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewEmailIn(q)
		id, err := r.TicketIDByNumber(ctx, d.TenantID, ref)
		if err != nil || id == "" {
			return err
		}
		token, err = r.EnsureReplyToken(ctx, d.TenantID, id, d.UserID, fresh)
		return err
	})
	if err != nil || token == "" {
		if err != nil {
			c.log.Warn("notify: reply token not minted", "err", err)
		}
		return ""
	}
	return PlusAddress(c.cfg.SMTP.From, token)
}

func newReplyToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func ticketRefFromLink(link string) string {
	const marker = "/tickets/"
	idx := strings.LastIndex(link, marker)
	if idx < 0 {
		return ""
	}
	ref := strings.TrimSpace(link[idx+len(marker):])
	if i := strings.IndexAny(ref, "?#/"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

func (c *Consumer) sendDigest(ctx context.Context, nn *repo.Notify, items []repo.Delivery) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	first := items[0]
	if !c.mailer.Configured() {
		var err error
		for _, id := range ids {
			err = errors.Join(err, c.finishEmail(ctx, nn, id, "skipped", "smtp not configured", nil))
		}
		return err
	}
	body, _ := nn.MergeDigestTitles(items)
	if err := c.mailer.Send(first.Target, "Your daily quikticket digest", body); err != nil {
		status := "pending"
		var next *time.Time
		if first.Attempts >= maxAttempts {
			status = "dead"
		} else {
			t := c.clk.Now().Add(30 * time.Minute)
			next = &t
		}
		var ferr error
		for _, id := range ids {
			ferr = errors.Join(ferr, c.finishEmail(ctx, nn, id, status, err.Error(), next))
		}
		return ferr
	}
	if err := nn.MarkEmailsSent(ctx, ids); err != nil {
		c.log.Error("notify: mark digest sent failed; retrying", "err", err)
		if err2 := nn.MarkEmailsSent(ctx, ids); err2 != nil {
			c.log.Error("notify: mark digest sent retry failed", "err", err2)
			return err2
		}
	}
	return nil
}

func (c *Consumer) digestLoc(ctx context.Context, nn *repo.Notify, tenantID string) *time.Location {
	tz, ok := nn.TenantTimezone(ctx, tenantID)
	if !ok {
		c.log.Info("notify: tenant timezone not stored; digest hour is UTC", "tenant", tenantID)
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		c.log.Info("notify: tenant timezone invalid; digest hour is UTC", "tenant", tenantID, "timezone", tz)
		return time.UTC
	}
	return loc
}

// deliverInApp is the inbox half of fan-out. A muted kind skips the row.
func deliverInApp(prefs repo.Prefs, kind string) bool {
	return prefs.Channels["in_app"] && !kindMuted(prefs.MutedKinds, kind)
}

// deliverEmail is the mail half of fan-out. Digest "off" and a muted kind both skip it.
func deliverEmail(prefs repo.Prefs, kind string) bool {
	return prefs.Channels["email"] && prefs.Digest != "off" && !kindMuted(prefs.MutedKinds, kind)
}

func kindMuted(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// mergeUserIDs appends extra user ids, skipping blanks and duplicates.
func mergeUserIDs(recipients []string, extra ...string) []string {
	seen := make(map[string]struct{}, len(recipients)+len(extra))
	out := make([]string, 0, len(recipients)+len(extra))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range recipients {
		add(id)
	}
	for _, id := range extra {
		add(id)
	}
	return out
}

func sendErrSafe(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fanoutSLA turns sla.breached / sla.warned outbox rows into inbox entries for
// the people who can still act: the assignee, the requester (their ticket is
// late — they deserve honesty), and the escalation team when one was pulled in.
func (c *Consumer) fanoutSLA(ctx context.Context, q db.Querier, ev repo.ClaimedEvent) error {
	var p struct {
		TicketID   string   `json:"ticket_id"`
		Number     string   `json:"number"`
		Title      string   `json:"title"`
		Kind       string   `json:"kind"`
		Policy     string   `json:"policy"`
		DueAt      string   `json:"due_at"`
		AssigneeID string   `json:"assignee_id"`
		Requester  string   `json:"requester_id"`
		Escalate   []string `json:"escalate_user_ids"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.TicketID == "" {
		return nil // malformed: processed, nothing sane to send
	}
	detail := slaPhase(p.Kind) + " (policy " + p.Policy + ")"
	link := c.cfg.Notify.BaseURL + "/tickets/" + p.Number

	nn := repo.NewNotify(q)
	type recipient struct {
		userID, kind, title, body string
	}
	var to []recipient
	add := func(userID, kind string) {
		if userID == "" {
			return
		}
		d := Data{Number: p.Number, Title: p.Title, Detail: detail, Link: link}
		title, body := render(kind, d)
		to = append(to, recipient{userID: userID, kind: kind, title: title, body: body})
	}
	notifKind := "sla_breached"
	if ev.EventType == "sla.warned" {
		notifKind = "sla_warned"
	}
	add(p.AssigneeID, notifKind)
	add(p.Requester, notifKind)
	escKind := "sla_escalated"
	if ev.EventType == "sla.warned" {
		escKind = "sla_warned"
	}
	for _, u := range p.Escalate {
		add(u, escKind)
	}

	for _, r := range to {
		prefs, err := nn.GetPrefs(ctx, ev.TenantID, r.userID)
		if err != nil {
			return err
		}
		var notifID string
		if deliverInApp(prefs, r.kind) {
			notifID, err = nn.InsertNotification(ctx, ev.TenantID, r.userID, r.kind, r.title, r.body, link, p.TicketID)
			if err != nil {
				return err
			}
		}
		if deliverEmail(prefs, r.kind) {
			email, err := nn.EmailOf(ctx, r.userID)
			if err != nil || email == "" {
				continue
			}
			channel, when := c.emailSchedule(prefs, c.digestLoc(ctx, nn, ev.TenantID))
			if err := nn.QueueEmail(ctx, ev.TenantID, notifID, r.userID, channel,
				r.kind, r.title, r.body, link, email, when); err != nil {
				return err
			}
		}
	}

	var chat chatCard
	if len(to) > 0 {
		chat = chatCard{title: to[0].title, body: to[0].body, link: link}
	}
	endpoints, err := nn.ActiveEndpointsFor(ctx, ev.TenantID, ev.EventType)
	if err != nil {
		return err
	}
	if len(endpoints) > 0 {
		body, _ := json.Marshal(map[string]any{
			"event":         ev.EventType,
			"event_id":      ev.ID,
			"tenant_id":     ev.TenantID,
			"ticket_id":     p.TicketID,
			"ticket_number": p.Number,
			"occurred_at":   c.occurredAt(ev),
			"data":          json.RawMessage(ev.Payload),
		})
		for _, ep := range endpoints {
			b := body
			if card, ok := chat.payload(ep.Platform); ok {
				b = card
			}
			if err := nn.QueueWebhook(ctx, ev.TenantID, ep.ID, ev.EventType, b); err != nil {
				return err
			}
		}
	}
	return nil
}

func slaPhase(kind string) string {
	switch kind {
	case "first_response":
		return "first response"
	case "first_fix":
		return "first fix"
	case "resolution":
		return "resolution"
	}
	return kind
}

// fanoutChange turns change.* / approval.* outbox rows into inbox entries.
// Unlike the ticket and SLA fan-outs the payload already carries the audience:
// the change service knows who was asked (candidates survive role expansion
// at emit time), the consumer must not re-derive it.
func (c *Consumer) fanoutChange(ctx context.Context, q db.Querier, ev repo.ClaimedEvent) error {
	var p struct {
		ChangeID   string   `json:"change_id"`
		Number     string   `json:"number"`
		Title      string   `json:"title"`
		Detail     string   `json:"detail"`
		Recipients []string `json:"recipients"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil || len(p.Recipients) == 0 {
		return nil // malformed or nobody to tell
	}
	kind := "change_updated"
	switch ev.EventType {
	case "change.submitted":
		kind = "approval_requested"
	case "approval.escalated":
		kind = "approval_escalated"
	}
	link := c.cfg.Notify.BaseURL + "/changes/" + p.Number
	ct, cb := render(kind, Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link})
	chat := chatCard{title: ct, body: cb, link: link}
	nn := repo.NewNotify(q)
	for _, uid := range p.Recipients {
		if uid == "" {
			continue
		}
		d := Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link}
		title, body := render(kind, d)
		prefs, err := nn.GetPrefs(ctx, ev.TenantID, uid)
		if err != nil {
			return err
		}
		var notifID string
		if deliverInApp(prefs, kind) {
			notifID, err = nn.InsertNotification(ctx, ev.TenantID, uid, kind, title, body, link, p.ChangeID)
			if err != nil {
				return err
			}
		}
		if deliverEmail(prefs, kind) {
			email, err := nn.EmailOf(ctx, uid)
			if err != nil || email == "" {
				continue
			}
			channel, when := c.emailSchedule(prefs, c.digestLoc(ctx, nn, ev.TenantID))
			if err := nn.QueueEmail(ctx, ev.TenantID, notifID, uid, channel,
				kind, title, body, link, email, when); err != nil {
				return err
			}
		}
	}
	// Webhooks subscribe to event patterns, not people: raw payload like tickets.
	endpoints, err := nn.ActiveEndpointsFor(ctx, ev.TenantID, ev.EventType)
	if err != nil {
		return err
	}
	if len(endpoints) > 0 {
		body, _ := json.Marshal(map[string]any{
			"event":         ev.EventType,
			"event_id":      ev.ID,
			"tenant_id":     ev.TenantID,
			"change_id":     p.ChangeID,
			"change_number": p.Number,
			"occurred_at":   c.occurredAt(ev),
			"data":          json.RawMessage(ev.Payload),
		})
		for _, ep := range endpoints {
			b := body
			if p, ok := chat.payload(ep.Platform); ok {
				b = p
			}
			if err := nn.QueueWebhook(ctx, ev.TenantID, ep.ID, ev.EventType, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// fanoutProblem turns problem.* / incident.* outbox rows into inbox entries
// (and webhook deliveries). Like fanoutChange the payload carries its
// audience pre-computed by the emitting service; the consumer never re-reads
// problem tables.
func (c *Consumer) fanoutProblem(ctx context.Context, q db.Querier, ev repo.ClaimedEvent) error {
	var p struct {
		ID         string   `json:"id"`
		Number     string   `json:"number"`
		Title      string   `json:"title"`
		Detail     string   `json:"detail"`
		Recipients []string `json:"recipients"`
		OwnerID    string   `json:"owner_id"`
		Owner      string   `json:"owner"`
		ReporterID string   `json:"reporter_id"`
		Reporter   string   `json:"reporter"`
		CreatedBy  string   `json:"created_by"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return nil // malformed: processed, nothing sane to send
	}
	// problem.created often ships an empty recipients list. Still tell the
	// owner or reporter when the payload names them, and always deliver webhooks.
	p.Recipients = mergeUserIDs(p.Recipients, p.OwnerID, p.Owner, p.ReporterID, p.Reporter, p.CreatedBy)
	kind := "problem_updated"
	link := c.cfg.Notify.BaseURL + "/problems/" + p.Number
	if strings.HasPrefix(ev.EventType, "incident.") {
		link = c.cfg.Notify.BaseURL + "/incidents/" + p.Number
		switch ev.EventType {
		case "incident.declared":
			kind = "incident_declared"
		case "incident.comms":
			kind = "incident_update"
		case "incident.resolved":
			kind = "incident_resolved"
		case "incident.pir_completed":
			kind = "incident_pir_complete"
		}
	}
	pc, pb := render(kind, Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link})
	chat := chatCard{title: pc, body: pb, link: link}
	nn := repo.NewNotify(q)
	for _, uid := range p.Recipients {
		if uid == "" {
			continue
		}
		d := Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link}
		title, body := render(kind, d)
		prefs, err := nn.GetPrefs(ctx, ev.TenantID, uid)
		if err != nil {
			return err
		}
		var notifID string
		if deliverInApp(prefs, kind) {
			notifID, err = nn.InsertNotification(ctx, ev.TenantID, uid, kind, title, body, link, p.ID)
			if err != nil {
				return err
			}
		}
		if deliverEmail(prefs, kind) {
			email, err := nn.EmailOf(ctx, uid)
			if err != nil || email == "" {
				continue
			}
			channel, when := c.emailSchedule(prefs, c.digestLoc(ctx, nn, ev.TenantID))
			if err := nn.QueueEmail(ctx, ev.TenantID, notifID, uid, channel,
				kind, title, body, link, email, when); err != nil {
				return err
			}
		}
	}
	endpoints, err := nn.ActiveEndpointsFor(ctx, ev.TenantID, ev.EventType)
	if err != nil {
		return err
	}
	if len(endpoints) > 0 {
		body, _ := json.Marshal(map[string]any{
			"event":       ev.EventType,
			"event_id":    ev.ID,
			"tenant_id":   ev.TenantID,
			"id":          p.ID,
			"number":      p.Number,
			"occurred_at": c.occurredAt(ev),
			"data":        json.RawMessage(ev.Payload),
		})
		for _, ep := range endpoints {
			b := body
			if p, ok := chat.payload(ep.Platform); ok {
				b = p
			}
			if err := nn.QueueWebhook(ctx, ev.TenantID, ep.ID, ev.EventType, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// fanoutCatalog turns catalog.order_* outbox rows into inbox entries. Like
// fanoutChange the payload carries its audience pre-computed — managers for
// requests, the requester for decisions — and the consumer never re-reads
// catalog tables.
func (c *Consumer) fanoutCatalog(ctx context.Context, q db.Querier, ev repo.ClaimedEvent) error {
	var p struct {
		OrderID    string   `json:"order_id"`
		Number     string   `json:"number"`
		Title      string   `json:"title"`
		Detail     string   `json:"detail"`
		Recipients []string `json:"recipients"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil || len(p.Recipients) == 0 {
		return nil
	}
	kind := "order_requested"
	switch ev.EventType {
	case "catalog.order_approved":
		kind = "order_approved"
	case "catalog.order_rejected":
		kind = "order_rejected"
	case "catalog.order_fulfilled":
		kind = "order_fulfilled"
	}
	link := c.cfg.Notify.BaseURL + "/orders/" + p.Number
	oc, ob := render(kind, Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link})
	chat := chatCard{title: oc, body: ob, link: link}
	nn := repo.NewNotify(q)
	for _, uid := range p.Recipients {
		if uid == "" {
			continue
		}
		d := Data{Number: p.Number, Title: p.Title, Detail: p.Detail, Link: link}
		title, body := render(kind, d)
		prefs, err := nn.GetPrefs(ctx, ev.TenantID, uid)
		if err != nil {
			return err
		}
		var notifID string
		if deliverInApp(prefs, kind) {
			notifID, err = nn.InsertNotification(ctx, ev.TenantID, uid, kind, title, body, link, p.OrderID)
			if err != nil {
				return err
			}
		}
		if deliverEmail(prefs, kind) {
			email, err := nn.EmailOf(ctx, uid)
			if err != nil || email == "" {
				continue
			}
			channel, when := c.emailSchedule(prefs, c.digestLoc(ctx, nn, ev.TenantID))
			if err := nn.QueueEmail(ctx, ev.TenantID, notifID, uid, channel,
				kind, title, body, link, email, when); err != nil {
				return err
			}
		}
	}
	endpoints, err := nn.ActiveEndpointsFor(ctx, ev.TenantID, ev.EventType)
	if err != nil {
		return err
	}
	if len(endpoints) > 0 {
		body, _ := json.Marshal(map[string]any{
			"event":       ev.EventType,
			"event_id":    ev.ID,
			"tenant_id":   ev.TenantID,
			"order_id":    p.OrderID,
			"number":      p.Number,
			"occurred_at": c.occurredAt(ev),
			"data":        json.RawMessage(ev.Payload),
		})
		for _, ep := range endpoints {
			b := body
			if p, ok := chat.payload(ep.Platform); ok {
				b = p
			}
			if err := nn.QueueWebhook(ctx, ev.TenantID, ep.ID, ev.EventType, b); err != nil {
				return err
			}
		}
	}
	return nil
}
