// Package notify turns outbox events into things people see: an in-app inbox with
// an SSE live stream, email with quiet hours and digests, and signed outbound
// webhooks. Delivery is at-least-once with backoff; the inbox rows double as the
// audit trail of who was told what.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// ErrNoActor guards internal callers that forgot to put an actor on ctx.
var ErrNoActor = errors.New("notify: no actor on context")

// ErrInvalid marks input errors the handlers answer with 400.
var ErrInvalid = errors.New("notify: invalid input")

// Service is the user-facing side: inbox, mark-read, preferences, SSE.
type Service struct {
	cfg  *config.Config
	pool *pgxpool.Pool
	log  *slog.Logger
	// sseLive counts open /events/stream connections (see sse.go Stream).
	sseLive atomic.Int64
	// sseHub multiplexes one PostgreSQL listener across all local streams.
	sseHub *sseHub
	// auditor, when set, records webhook endpoint changes to the
	// tamper-evident governance trail.
	auditor *audit.Service
}

// New builds the notification service.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{
		cfg: cfg, pool: pool, log: logger.With("component", "notify"),
		sseHub: newSSEHub(pool),
	}
}

func (s *Service) repo(ctx context.Context) *repo.Notify {
	return repo.NewNotify(db.QuerierFrom(ctx, s.pool))
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok || a.UserID == "" {
		return a, ErrNoActor
	}
	return a, nil
}

// Inbox is the caller's own notifications plus the unread count that drives the bell.
func (s *Service) Inbox(ctx context.Context, unreadOnly bool, limit int) ([]repo.Notification, int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	items, err := s.repo(ctx).ListNotifications(ctx, a.TenantID, a.UserID, unreadOnly, limit)
	if err != nil {
		return nil, 0, err
	}
	unread, err := s.repo(ctx).UnreadCount(ctx, a.TenantID, a.UserID)
	if err != nil {
		return nil, 0, err
	}
	return items, unread, nil
}

// MarkRead marks one of the caller's notifications.
func (s *Service) MarkRead(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return s.repo(ctx).MarkRead(ctx, a.TenantID, a.UserID, id)
}

// MarkAllRead empties the badge and reports how many were marked.
func (s *Service) MarkAllRead(ctx context.Context) (int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return 0, err
	}
	return s.repo(ctx).MarkAllRead(ctx, a.TenantID, a.UserID)
}

// PrefsInput is the PUT body for preferences.
// A nil MutedKinds means "leave stored mutes alone"; an empty slice clears them.
type PrefsInput struct {
	Channels   map[string]bool `json:"channels"`
	Digest     string          `json:"digest,omitempty"`
	QuietHours json.RawMessage `json:"quiet_hours,omitempty"`
	MutedKinds *[]string       `json:"muted_kinds,omitempty"`
}

// Validate the shape before touching the database: bad channel names or quiet hours
// that cannot be parsed are user errors, caught at the API, not silently ignored.
// Push and SMS are known channels, but only when the matching flag is on.
// A nil config cannot see those flags, so it rejects both.
func (in PrefsInput) Validate(cfg *config.Config) error {
	pushOn := cfg != nil && cfg.Flags.NotifyPush
	smsOn := cfg != nil && cfg.Flags.NotifySMS
	for k := range in.Channels {
		switch k {
		case "in_app", "email":
		case "push":
			if !pushOn {
				return fmt.Errorf("%w: channel %q is not enabled", ErrInvalid, k)
			}
		case "sms":
			if !smsOn {
				return fmt.Errorf("%w: channel %q is not enabled", ErrInvalid, k)
			}
		default:
			return fmt.Errorf("%w: unknown channel %q (want in_app|email)", ErrInvalid, k)
		}
	}
	switch in.Digest {
	case "", "instant", "daily", "off":
	default:
		return fmt.Errorf("%w: digest must be instant|daily|off", ErrInvalid)
	}
	if len(in.QuietHours) > 0 && !isJSONArrayNull(in.QuietHours) {
		if _, err := parseQuiet(in.QuietHours); err != nil {
			return err
		}
	}
	return nil
}

// GetPrefs returns the caller's channel configuration.
func (s *Service) GetPrefs(ctx context.Context) (repo.Prefs, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Prefs{}, err
	}
	return s.repo(ctx).GetPrefs(ctx, a.TenantID, a.UserID)
}

// SetPrefs replaces the caller's preferences after validation.
func (s *Service) SetPrefs(ctx context.Context, in PrefsInput) (repo.Prefs, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Prefs{}, err
	}
	if err := in.Validate(s.cfg); err != nil {
		return repo.Prefs{}, err
	}
	qh, err := s.quietHoursForUpdate(ctx, a.TenantID, a.UserID, in.QuietHours)
	if err != nil {
		return repo.Prefs{}, err
	}
	muted, err := s.mutedForUpdate(ctx, a.TenantID, a.UserID, in.MutedKinds)
	if err != nil {
		return repo.Prefs{}, err
	}
	digest := strings.ToLower(strings.TrimSpace(in.Digest))
	if digest == "" {
		digest = "instant"
	}
	return s.repo(ctx).UpsertPrefs(ctx, a.TenantID, a.UserID, repo.Prefs{
		Channels: in.Channels, Digest: digest, QuietHours: qh, MutedKinds: muted,
	})
}

// mutedForUpdate keeps stored kinds when the caller omits the field.
// An explicit list, including an empty one, replaces them.
func (s *Service) mutedForUpdate(ctx context.Context, tenantID, userID string, incoming *[]string) ([]string, error) {
	if incoming == nil {
		stored, err := s.repo(ctx).GetPrefs(ctx, tenantID, userID)
		if err != nil {
			return nil, err
		}
		return resolveMuted(nil, stored.MutedKinds), nil
	}
	return resolveMuted(incoming, nil), nil
}

func resolveMuted(incoming *[]string, stored []string) []string {
	if incoming == nil {
		return normalizeKinds(stored)
	}
	return normalizeKinds(*incoming)
}

func normalizeKinds(in []string) []string {
	out := []string{}
	seen := map[string]struct{}{}
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// quietHoursForUpdate keeps stored hours when the caller omits the field.
// An explicit empty object, empty array, or null clears them.
func (s *Service) quietHoursForUpdate(ctx context.Context, tenantID, userID string, incoming json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(incoming)) == 0 {
		stored, err := s.repo(ctx).GetPrefs(ctx, tenantID, userID)
		if err != nil {
			return nil, err
		}
		return resolveQuietHours(nil, stored.QuietHours), nil
	}
	return resolveQuietHours(incoming, nil), nil
}

func resolveQuietHours(incoming, stored json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(incoming)) == 0 {
		if len(bytes.TrimSpace(stored)) == 0 {
			return json.RawMessage(`{}`)
		}
		return stored
	}
	if isJSONArrayNull(incoming) || string(bytes.TrimSpace(incoming)) == "{}" {
		return json.RawMessage(`{}`)
	}
	return incoming
}

// ---------------------------------------------------------------------------
// Outbound webhook endpoints (manager capability, shared with routing config)
// ---------------------------------------------------------------------------

// WebhookInput is the PUT payload for an endpoint. Platform picks the payload
// shape: generic (signed raw event JSON, the default), slack or msteams
// (human text cards from the notification templates).
type WebhookInput struct {
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	Events   []string `json:"events,omitempty"`
	Platform string   `json:"platform,omitempty"`
	IsActive *bool    `json:"is_active,omitempty"`
}

func (in WebhookInput) Validate() error {
	if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		return fmt.Errorf("%w: url must start with http:// or https://", ErrInvalid)
	}
	switch in.Platform {
	case "", "generic", "slack", "msteams":
	default:
		return fmt.Errorf("%w: platform must be generic, slack or msteams", ErrInvalid)
	}
	return nil
}

// ListWebhooks returns the tenant's outbound integrations.
func (s *Service) ListWebhooks(ctx context.Context) ([]repo.WebhookEndpoint, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListWebhookEndpoints(ctx, a.TenantID)
}

// UpsertWebhook creates or replaces an endpoint by name.
func (s *Service) UpsertWebhook(ctx context.Context, name string, in WebhookInput) (repo.WebhookEndpoint, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.WebhookEndpoint{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return repo.WebhookEndpoint{}, err
	}
	if err := in.Validate(); err != nil {
		return repo.WebhookEndpoint{}, err
	}
	if err := ValidateWebhookURL(in.URL, s.cfg.Notify.AllowPrivateWebhooks); err != nil {
		return repo.WebhookEndpoint{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if len(strings.TrimSpace(name)) < 2 {
		return repo.WebhookEndpoint{}, fmt.Errorf("%w: webhook name required", ErrInvalid)
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	platform := strings.ToLower(strings.TrimSpace(in.Platform))
	ep, err := s.repo(ctx).UpsertWebhookEndpoint(ctx, a.TenantID, strings.TrimSpace(name), in.URL, in.Secret, platform, in.Events, active)
	if err != nil {
		return ep, err
	}
	if err := s.auditLog(ctx, "webhook.upsert", "webhook", name, "outbound webhook defined or updated",
		map[string]any{"url": in.URL, "events": in.Events, "platform": ep.Platform, "id": ep.ID}); err != nil {
		return ep, err
	}
	return ep, nil
}

// DeleteWebhook removes an endpoint.
func (s *Service) DeleteWebhook(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return err
	}
	if err := s.repo(ctx).DeleteWebhookEndpoint(ctx, a.TenantID, id); err != nil {
		return err
	}
	return s.auditLog(ctx, "webhook.delete", "webhook", id, "outbound webhook removed", nil)
}

// Unread is the cheap badge poll (also used by SSE heartbeats to fix drift).
func (s *Service) Unread(ctx context.Context) (int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return 0, err
	}
	return s.repo(ctx).UnreadCount(ctx, a.TenantID, a.UserID)
}

// WithAudit installs the governance trail logger (nil-safe at call sites).
func (s *Service) WithAudit(a *audit.Service) *Service { s.auditor = a; return s }

// A failed audit row fails the operation: silently skipped entries would be
// invisible gaps, which is exactly what the trail exists to prevent.
func (s *Service) auditLog(ctx context.Context, action, entity, entityID, summary string, detail any) error {
	if s.auditor == nil {
		return nil
	}
	return s.auditor.Log(ctx, action, entity, entityID, summary, detail)
}
