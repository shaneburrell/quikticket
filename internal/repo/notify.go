package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Notification-domain errors.
var (
	ErrNotificationNotFound = errors.New("notify: notification not found")
	ErrEndpointNotFound     = errors.New("notify: webhook endpoint not found")
)

// Notification is one in-app inbox row: what happened, linked entity, read state.
type Notification struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	Link       string     `json:"link"`
	EntityID   string     `json:"entity_id,omitempty"`
	EntityType string     `json:"entity_type,omitempty"`
	EntityRef  string     `json:"entity_ref,omitempty"`
	ReadAt     *time.Time `json:"read_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Prefs is one user's channel configuration.
// MutedKinds lists notification kinds that skip inbox and email.
// An empty list mutes nothing. Webhooks ignore it.
type Prefs struct {
	Channels   map[string]bool `json:"channels"`
	Digest     string          `json:"digest"`
	QuietHours json.RawMessage `json:"quiet_hours"`
	MutedKinds []string        `json:"muted_kinds"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// Delivery is a queued outbound email attempt.
type Delivery struct {
	ID             string
	NotificationID string
	UserID         string
	Channel        string // email | email_digest
	Target         string
	Attempts       int
	Title          string
	Body           string
	Link           string
	Kind           string
	CreatedAt      time.Time
	TenantID       string
}

// WebhookEndpoint is an outbound integration URL with its HMAC secret.
// Platform picks the payload shape: generic sends the signed event JSON,
// slack/msteams get human text cards rendered from notification templates.
type WebhookEndpoint struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	URL           string     `json:"url"`
	Secret        string     `json:"-"`
	Events        []string   `json:"events"`
	Platform      string     `json:"platform"`
	IsActive      bool       `json:"is_active"`
	LastError     string     `json:"last_error,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
}

// ChatPlatform reports whether this endpoint wants chat-card payloads.
func (w WebhookEndpoint) ChatPlatform() bool {
	return w.Platform == "slack" || w.Platform == "msteams"
}

// WebhookDelivery is a queued outbound POST.
type WebhookDelivery struct {
	ID         string
	EndpointID string
	Secret     string
	URL        string
	EventType  string
	Payload    json.RawMessage
	Attempts   int
}

// ClaimedEvent is one claimed row from the transactional outbox.
type ClaimedEvent struct {
	ID          string
	TenantID    string
	AggregateID string
	EventType   string
	Payload     json.RawMessage
	Attempts    int
	CreatedAt   time.Time
}

// Notify owns the notification/inbox/webhook SQL.
type Notify struct {
	Q db.Querier
}

// NewNotify wraps a pool or transaction.
func NewNotify(q db.Querier) *Notify { return &Notify{Q: q} }

// ---------------------------------------------------------------------------
// Inbox
// ---------------------------------------------------------------------------

// InsertNotification writes an inbox row and pokes LISTEN/NOTIFY so open SSE
// streams learn about it without waiting for the browser's next poll. The notify
// rides the same transaction: if the row rolls back, no phantom page appears.
func (r *Notify) InsertNotification(ctx context.Context, tenantID, userID, kind, title, body, link, entityID string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO notifications (tenant_id, user_id, kind, title, body, link, entity_id)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, NULLIF($7, '')::uuid)
		RETURNING id`,
		tenantID, userID, kind, title, body, link, entityID).Scan(&id)
	if err != nil {
		return "", err
	}
	entityType, entityRef := notificationEntity(link)
	msg, _ := json.Marshal(map[string]string{
		"notification_id": id, "user_id": userID, "kind": kind,
		"title": title, "link": link, "tenant_id": tenantID,
		"entity_type": entityType, "entity_ref": entityRef,
	})
	if _, err := r.Q.Exec(ctx, `SELECT pg_notify('qt_inbox', $1)`, string(msg)); err != nil {
		return "", err
	}
	return id, nil
}

// ListNotifications returns the newest inbox rows for one user.
func (r *Notify) ListNotifications(ctx context.Context, tenantID, userID string, unreadOnly bool, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 25
	}
	where := `tenant_id = $1 AND user_id = $2::uuid`
	if unreadOnly {
		where += ` AND read_at IS NULL`
	}
	rows, err := r.Q.Query(ctx, fmt.Sprintf(`
		SELECT id, kind, title, body, link, coalesce(entity_id::text, ''), read_at, created_at
		FROM notifications WHERE %s
		ORDER BY created_at DESC LIMIT $3`, where), tenantID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Notification{}
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.Link, &n.EntityID, &n.ReadAt, &n.CreatedAt); err != nil {
			return nil, err
		}
		n.EntityType, n.EntityRef = notificationEntity(n.Link)
		out = append(out, n)
	}
	return out, rows.Err()
}

// UnreadCount powers the bell badge.
func (r *Notify) UnreadCount(ctx context.Context, tenantID, userID string) (int, error) {
	var n int
	err := r.Q.QueryRow(ctx, `
		SELECT count(*) FROM notifications
		WHERE tenant_id = $1 AND user_id = $2::uuid AND read_at IS NULL`, tenantID, userID).Scan(&n)
	return n, err
}

// MarkRead marks one notification (owned by the user only).
func (r *Notify) MarkRead(ctx context.Context, tenantID, userID, id string) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE notifications SET read_at = clock_timestamp()
		WHERE id = $1 AND tenant_id = $2 AND user_id = $3::uuid AND read_at IS NULL`,
		id, tenantID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotificationNotFound
	}
	return nil
}

// MarkAllRead drains the badge; returns how many were marked.
func (r *Notify) MarkAllRead(ctx context.Context, tenantID, userID string) (int, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE notifications SET read_at = clock_timestamp()
		WHERE tenant_id = $1 AND user_id = $2::uuid AND read_at IS NULL`, tenantID, userID)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// GetNotification fetches one of the user's own rows (SSE payload hydration).
func (r *Notify) GetNotification(ctx context.Context, tenantID, userID, id string) (Notification, error) {
	var n Notification
	err := r.Q.QueryRow(ctx, `
		SELECT id, kind, title, body, link, coalesce(entity_id::text, ''), read_at, created_at
		FROM notifications WHERE id = $1 AND tenant_id = $2 AND user_id = $3::uuid`,
		id, tenantID, userID).
		Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.Link, &n.EntityID, &n.ReadAt, &n.CreatedAt)
	if db.IsNotFound(err) {
		return n, ErrNotificationNotFound
	}
	n.EntityType, n.EntityRef = notificationEntity(n.Link)
	return n, err
}

func notificationEntity(link string) (string, string) {
	u, err := url.Parse(link)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		switch parts[i] {
		case "tickets":
			return "ticket", parts[i+1]
		case "changes":
			return "change", parts[i+1]
		case "problems":
			return "problem", parts[i+1]
		case "incidents":
			return "incident", parts[i+1]
		case "kb":
			return "knowledge_article", parts[i+1]
		case "orders":
			return "catalog_order", parts[i+1]
		}
	}
	return "", ""
}

// ---------------------------------------------------------------------------
// Preferences
// ---------------------------------------------------------------------------

// GetPrefs returns stored preferences or the defaults (no row = defaults).
func (r *Notify) GetPrefs(ctx context.Context, tenantID, userID string) (Prefs, error) {
	p := Prefs{
		Channels:   map[string]bool{"in_app": true, "email": true},
		Digest:     "instant",
		QuietHours: json.RawMessage(`{}`),
		MutedKinds: []string{},
	}
	var ch, muted json.RawMessage
	err := r.Q.QueryRow(ctx, `
		SELECT channels, digest, quiet_hours, muted_kinds, updated_at
		FROM notification_prefs WHERE tenant_id = $1 AND user_id = $2::uuid`, tenantID, userID).
		Scan(&ch, &p.Digest, &p.QuietHours, &muted, &p.UpdatedAt)
	if db.IsNotFound(err) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if len(ch) > 0 {
		_ = json.Unmarshal(ch, &p.Channels)
	}
	if p.Channels == nil {
		p.Channels = map[string]bool{"in_app": true, "email": true}
	}
	if len(p.QuietHours) == 0 {
		p.QuietHours = json.RawMessage(`{}`)
	}
	if len(muted) > 0 {
		_ = json.Unmarshal(muted, &p.MutedKinds)
	}
	if p.MutedKinds == nil {
		p.MutedKinds = []string{}
	}
	return p, nil
}

// UpsertPrefs replaces a user's preferences.
func (r *Notify) UpsertPrefs(ctx context.Context, tenantID, userID string, p Prefs) (Prefs, error) {
	if p.Digest == "" {
		p.Digest = "instant"
	}
	if p.Channels == nil {
		p.Channels = map[string]bool{"in_app": true, "email": true}
	}
	if len(p.QuietHours) == 0 {
		p.QuietHours = json.RawMessage(`{}`)
	}
	if p.MutedKinds == nil {
		p.MutedKinds = []string{}
	}
	ch, _ := json.Marshal(p.Channels)
	muted, _ := json.Marshal(p.MutedKinds)
	_, err := r.Q.Exec(ctx, `
		INSERT INTO notification_prefs (tenant_id, user_id, channels, digest, quiet_hours, muted_kinds)
		VALUES ($1, $2::uuid, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, user_id) DO UPDATE
		SET channels = EXCLUDED.channels, digest = EXCLUDED.digest,
		    quiet_hours = EXCLUDED.quiet_hours, muted_kinds = EXCLUDED.muted_kinds,
		    updated_at = clock_timestamp()`,
		tenantID, userID, ch, p.Digest, p.QuietHours, muted)
	if err != nil {
		return p, err
	}
	return r.GetPrefs(ctx, tenantID, userID)
}

// AllEmailsForStaff is a convenience for the (rare) "notify the whole queue" case:
// the active staff emails of a tenant. Kept here so no service writes raw SQL.
func (r *Notify) EmailOf(ctx context.Context, userID string) (string, error) {
	var email string
	err := r.Q.QueryRow(ctx, `SELECT email FROM users WHERE id = $1::uuid AND is_active`, userID).Scan(&email)
	if db.IsNotFound(err) {
		return "", errors.New("notify: user absent or disabled")
	}
	return email, err
}

// TenantName resolves the tenant display name for email subjects.
func (r *Notify) TenantName(ctx context.Context, tenantID string) string {
	var name string
	_ = r.Q.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1::uuid`, tenantID).Scan(&name)
	return name
}

// TenantTimezone returns the tenant's stored IANA zone. ok is false when the
// tenant is missing. An empty stored value is reported as not ok so callers
// can say they fell back to UTC.
func (r *Notify) TenantTimezone(ctx context.Context, tenantID string) (string, bool) {
	var tz string
	err := r.Q.QueryRow(ctx, `SELECT timezone FROM tenants WHERE id = $1::uuid`, tenantID).Scan(&tz)
	if err != nil || strings.TrimSpace(tz) == "" {
		return "", false
	}
	return tz, true
}

// ---------------------------------------------------------------------------
// Email deliveries
// ---------------------------------------------------------------------------

// QueueEmail schedules one outbound email attempt carrying its own rendered text.
func (r *Notify) QueueEmail(ctx context.Context, tenantID, notificationID, userID, channel, kind, title, body, link, target string, when time.Time) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO notification_deliveries (tenant_id, notification_id, user_id, channel, kind, title, body, link, target, next_attempt_at)
		VALUES ($1, NULLIF($2, '')::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, $10)`,
		tenantID, notificationID, userID, channel, kind, title, body, link, target, when.UTC())
	return err
}

// claimLeaseSQL pushes next_attempt_at forward for one in-flight send.
// col is the pre-update attempts column (for example "d.attempts"); the
// exponent uses that value plus one — the count FinishEmail/FinishWebhook
// will see — and matches that path's backoff: 2^min(attempt,6) * 30s.
// Finish still overwrites next_attempt_at: a retry stores the new schedule,
// and a terminal status clears the lease and leaves the pending scan.
func claimLeaseSQL(col string) string {
	// 1<<n matches the consumer backoff (time.Duration(1<<attempt) * 30s).
	// Parentheses keep the shift inside the interval multiply: * binds tighter than <<.
	return `clock_timestamp() + ((1 << LEAST(` + col + ` + 1, 6)) * interval '30 seconds')`
}

// ClaimEmails leases due email rows. Attempts bump and next_attempt_at moves
// forward by claimLeaseSQL inside the claim, so a crash after the relay has
// accepted the message cannot reclaim the row until the lease expires.
// Senders are not safe to re-run inside that window.
//
// The extra second on the due check covers app-clock versus database-clock
// skew. QueueEmail stamps next_attempt_at from the process clock, and a
// database a few milliseconds behind would otherwise leave a "send now" row
// unclaimed until the next poll. Quiet-hour and backoff schedules are much
// longer than one second, so they stay deferred.
func (r *Notify) ClaimEmails(ctx context.Context, limit int) ([]Delivery, error) {
	rows, err := r.Q.Query(ctx, `
		WITH picked AS (
			SELECT d.id FROM notification_deliveries d
			WHERE d.status = 'pending'
			  AND d.next_attempt_at <= clock_timestamp() + interval '1 second'
			  AND d.channel IN ('email','email_digest')
			ORDER BY d.next_attempt_at
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		)
		UPDATE notification_deliveries d
		SET attempts = d.attempts + 1,
		    next_attempt_at = `+claimLeaseSQL("d.attempts")+`
		FROM picked WHERE d.id = picked.id
		RETURNING d.id, coalesce(d.notification_id::text, ''), coalesce(d.user_id::text, ''), d.channel, d.target, d.attempts,
		          d.title, d.body, d.link, d.kind, d.created_at, d.tenant_id::text
		`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		var d Delivery
		if err := rows.Scan(&d.ID, &d.NotificationID, &d.UserID, &d.Channel, &d.Target,
			&d.Attempts, &d.Title, &d.Body, &d.Link, &d.Kind, &d.CreatedAt, &d.TenantID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FinishEmail records the outcome of one attempt.
func (r *Notify) FinishEmail(ctx context.Context, id, status, errmsg string, nextAttempt *time.Time) error {
	if nextAttempt == nil {
		_, err := r.Q.Exec(ctx, `
			UPDATE notification_deliveries
			SET status = $2, last_error = $3, next_attempt_at = clock_timestamp(),
			    sent_at = CASE WHEN $2 = 'sent' THEN clock_timestamp() ELSE sent_at END
			WHERE id = $1`, id, status, truncateErr(errmsg))
		return err
	}
	// status is $2 so the parameter is referenced (an unused $n is 42P18) and
	// so a retry overwrites the claim lease's next_attempt_at.
	_, err := r.Q.Exec(ctx, `
		UPDATE notification_deliveries
		SET status = $2, last_error = $3, next_attempt_at = $4
		WHERE id = $1`, id, status, truncateErr(errmsg), nextAttempt.UTC())
	return err
}

// MarkEmailDeferredQuiet parks a delivery until quiet hours end.
func (r *Notify) MarkEmailDeferred(ctx context.Context, id string, when time.Time, why string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE notification_deliveries SET next_attempt_at = $2, last_error = $3 WHERE id = $1`,
		id, when.UTC(), truncateErr(why))
	return err
}

func truncateErr(s string) string {
	if len(s) > 500 {
		return s[:500]
	}
	return s
}

// MergeDigestTitles renders pending digest rows for one user into one body.
func (r *Notify) MergeDigestTitles(items []Delivery) (string, string) {
	var sb strings.Builder
	links := make([]string, 0, len(items))
	for i, d := range items {
		fmt.Fprintf(&sb, "%d. %s\n   %s\n", i+1, d.Title, d.Body)
		if d.Link != "" {
			links = append(links, d.Link)
		}
	}
	return sb.String(), strings.Join(links, "\n")
}

// MarkEmailsSent marks a batch as sent (digest path marks every row behind one email).
func (r *Notify) MarkEmailsSent(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	_, err := r.Q.Exec(ctx, fmt.Sprintf(
		`UPDATE notification_deliveries SET status = 'sent', sent_at = clock_timestamp() WHERE id IN (%s)`,
		strings.Join(ph, ",")), args...)
	return err
}

// ---------------------------------------------------------------------------
// Webhooks
// ---------------------------------------------------------------------------

// ListWebhookEndpoints returns the tenant's integrations.
func (r *Notify) ListWebhookEndpoints(ctx context.Context, tenantID string) ([]WebhookEndpoint, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, url, secret, events, platform, is_active, last_error, last_success_at
		FROM webhook_endpoints WHERE tenant_id = $1 ORDER BY lower(name)`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookEndpoint{}
	for rows.Next() {
		var w WebhookEndpoint
		if err := rows.Scan(&w.ID, &w.Name, &w.URL, &w.Secret, &w.Events, &w.Platform,
			&w.IsActive, &w.LastError, &w.LastSuccessAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// UpsertWebhookEndpoint creates or replaces an endpoint by name. platform is
// generic|slack|msteams; an empty string keeps the generic default.
func (r *Notify) UpsertWebhookEndpoint(ctx context.Context, tenantID, name, url, secret, platform string, events []string, active bool) (WebhookEndpoint, error) {
	if events == nil {
		events = []string{}
	}
	if platform == "" {
		platform = "generic"
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO webhook_endpoints (tenant_id, name, url, secret, events, platform, is_active)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET url = EXCLUDED.url, secret = EXCLUDED.secret,
		    events = EXCLUDED.events, platform = EXCLUDED.platform,
		    is_active = EXCLUDED.is_active
		RETURNING id`, tenantID, name, url, secret, events, platform, active).Scan(&id)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	rows, err := r.ListWebhookEndpoints(ctx, tenantID)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	for _, w := range rows {
		if w.ID == id {
			return w, nil
		}
	}
	return WebhookEndpoint{}, ErrEndpointNotFound
}

// DeleteWebhookEndpoint removes an integration.
func (r *Notify) DeleteWebhookEndpoint(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM webhook_endpoints WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrEndpointNotFound
	}
	return nil
}

// QueueWebhook schedules one signed POST.
func (r *Notify) QueueWebhook(ctx context.Context, tenantID, endpointID, eventType string, payload json.RawMessage) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO webhook_deliveries (tenant_id, endpoint_id, event_type, payload)
		VALUES ($1, $2::uuid, $3, $4)`, tenantID, endpointID, eventType, payload)
	return err
}

// ClaimWebhooks leases due webhook attempts. Same lease as ClaimEmails:
// the claim itself pushes next_attempt_at forward, and FinishWebhook
// overwrites it on a real retry or moves the row out of pending when done.
func (r *Notify) ClaimWebhooks(ctx context.Context, limit int) ([]WebhookDelivery, error) {
	rows, err := r.Q.Query(ctx, `
		WITH picked AS (
			SELECT w.id FROM webhook_deliveries w
			JOIN webhook_endpoints e ON e.id = w.endpoint_id AND e.is_active
			WHERE w.status = 'pending' AND w.next_attempt_at <= clock_timestamp() + interval '2 seconds'
			ORDER BY w.next_attempt_at
			FOR UPDATE OF w SKIP LOCKED
			LIMIT $1
		),
		bumped AS (
			UPDATE webhook_deliveries w
			SET attempts = w.attempts + 1,
			    next_attempt_at = `+claimLeaseSQL("w.attempts")+`
			FROM picked WHERE w.id = picked.id
			RETURNING w.id, w.endpoint_id, w.event_type, w.payload, w.attempts
		)
		SELECT b.id, b.endpoint_id, e.url, e.secret, b.event_type, b.payload, b.attempts
		FROM bumped b JOIN webhook_endpoints e ON e.id = b.endpoint_id AND e.is_active`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookDelivery{}
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(&d.ID, &d.EndpointID, &d.URL, &d.Secret, &d.EventType, &d.Payload, &d.Attempts); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FinishWebhook records the outcome of one webhook attempt.
func (r *Notify) FinishWebhook(ctx context.Context, id, status, errmsg string, responseCode int, nextAttempt *time.Time) error {
	if nextAttempt == nil {
		_, err := r.Q.Exec(ctx, `
			UPDATE webhook_deliveries
			SET status = $2, last_error = $3, response_status = $4,
			    next_attempt_at = clock_timestamp(),
			    sent_at = CASE WHEN $2 = 'sent' THEN clock_timestamp() ELSE sent_at END
			WHERE id = $1`, id, status, truncateErr(errmsg), responseCode)
		return err
	}
	// status is $2 so the retry references every parameter and overwrites the
	// claim lease. Terminal finishes (nextAttempt == nil) set status and
	// leave the row out of the pending scan.
	_, err := r.Q.Exec(ctx, `
		UPDATE webhook_deliveries SET status = $2, last_error = $3,
		       response_status = $4, next_attempt_at = $5
		WHERE id = $1`, id, status, truncateErr(errmsg), responseCode, nextAttempt.UTC())
	return err
}

// MarkEndpointResult keeps the UI's "last error / last success" honest.
func (r *Notify) MarkEndpointResult(ctx context.Context, endpointID string, ok bool, errmsg string) error {
	if ok {
		_, err := r.Q.Exec(ctx, `
			UPDATE webhook_endpoints SET last_error = '', last_success_at = clock_timestamp() WHERE id = $1::uuid`,
			endpointID)
		return err
	}
	_, err := r.Q.Exec(ctx, `UPDATE webhook_endpoints SET last_error = $2 WHERE id = $1::uuid`,
		endpointID, truncateErr(errmsg))
	return err
}

// EventPatternMatches reports whether an endpoint's event list wants eventType.
// An empty list subscribes to every event. A pattern matches when it equals the
// event, or when it ends in * and the event begins with the text before that
// star (ticket.* matches ticket.created). Exact patterns stay exact: sla.breach
// does not match sla.breached.
func EventPatternMatches(patterns []string, eventType string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pat := range patterns {
		if pat == eventType {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(eventType, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}

// ActiveEndpointsFor returns endpoints subscribed to an event type ('{}' means
// all, including a trailing-star prefix such as ticket.*). The fan-out loop
// uses ID and Platform; Events is filled so the match can be checked in Go.
func (r *Notify) ActiveEndpointsFor(ctx context.Context, tenantID, eventType string) ([]WebhookEndpoint, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, platform, events FROM webhook_endpoints
		WHERE tenant_id = $1 AND is_active`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookEndpoint{}
	for rows.Next() {
		var w WebhookEndpoint
		if err := rows.Scan(&w.ID, &w.Platform, &w.Events); err != nil {
			return nil, err
		}
		if !EventPatternMatches(w.Events, eventType) {
			continue
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Outbox drain
// ---------------------------------------------------------------------------

// ClaimOutbox atomically takes a batch of due events and bumps their attempt count.
func (r *Notify) ClaimOutbox(ctx context.Context, limit int) ([]ClaimedEvent, error) {
	// The claim marks what it takes: picked rows have their availability
	// deferred IN the same atomic CTE statement, so a second consumer
	// (a second worker replica, or the dev worker racing a test drain)
	// cannot re-claim an in-flight event and fan it out twice — measured
	// as duplicate ticket_commented rows and as drains that saw zero.
	// The backoff doubles per attempt and caps at 30 min; FinishOutbox or a
	// crash releases the row again (processed_at set, or retry later).
	// Order by created_at, id — not available_at. A retry pushes available_at
	// forward; once the event is due again it must still sit behind older
	// events, and the outer ORDER BY keeps RETURNING in that same order.
	rows, err := r.Q.Query(ctx, `
		WITH picked AS (
			SELECT e.id FROM outbox_events e
			WHERE e.processed_at IS NULL AND e.available_at <= clock_timestamp()
			ORDER BY e.created_at, e.id
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		),
		updated AS (
			UPDATE outbox_events e
			SET attempts = e.attempts + 1,
			    available_at = clock_timestamp() + LEAST(power(2, e.attempts)::int * interval '30 seconds', interval '30 minutes')
			FROM picked WHERE e.id = picked.id
			RETURNING e.id, e.tenant_id, e.aggregate_id, e.event_type, e.payload, e.attempts, e.created_at
		)
		SELECT id, tenant_id, aggregate_id, event_type, payload, attempts, created_at
		FROM updated
		ORDER BY created_at, id
		`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClaimedEvent{}
	for rows.Next() {
		var e ClaimedEvent
		if err := rows.Scan(&e.ID, &e.TenantID, &e.AggregateID, &e.EventType, &e.Payload, &e.Attempts, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// FinishOutbox marks an event done, or parks it for a later retry (giveUp after
// repeated failures so one poisoned row cannot wedge the queue).
func (r *Notify) FinishOutbox(ctx context.Context, id string, retryIn time.Duration, giveUp bool, errmsg string) error {
	if retryIn <= 0 && !giveUp {
		_, err := r.Q.Exec(ctx, `UPDATE outbox_events SET processed_at = clock_timestamp() WHERE id = $1`, id)
		return err
	}
	if giveUp {
		_, err := r.Q.Exec(ctx, `
			UPDATE outbox_events SET processed_at = clock_timestamp(), last_error = 'dead: ' || $2 WHERE id = $1`,
			id, truncateErr(errmsg))
		return err
	}
	_, err := r.Q.Exec(ctx, `
		UPDATE outbox_events SET attempts = attempts, available_at = clock_timestamp() + $2::interval, last_error = $3
		WHERE id = $1`, id, fmt.Sprintf("%d seconds", int(retryIn.Seconds())), truncateErr(errmsg))
	return err
}
