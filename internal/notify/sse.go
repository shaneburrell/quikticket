package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type inboxEvent struct {
	NotificationID string `json:"notification_id"`
	TenantID       string `json:"tenant_id"`
	UserID         string `json:"user_id"`
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Link           string `json:"link"`
	EntityType     string `json:"entity_type"`
	EntityRef      string `json:"entity_ref"`
}

// sseHub owns one lazy PostgreSQL LISTEN connection and fans each message out
// to all local EventSource clients. The connection exists only while at least one
// client is subscribed.
type sseHub struct {
	pool *pgxpool.Pool

	mu          sync.Mutex
	subscribers map[uint64]chan inboxEvent
	nextID      uint64
	generation  uint64
	running     bool
	starting    chan struct{}
	startErr    error
	cancel      context.CancelFunc
}

func newSSEHub(pool *pgxpool.Pool) *sseHub {
	return &sseHub{pool: pool, subscribers: map[uint64]chan inboxEvent{}}
}

func (h *sseHub) subscribe(ctx context.Context) (<-chan inboxEvent, func(), error) {
	for {
		h.mu.Lock()
		if h.running {
			ch, unsubscribe := h.addSubscriberLocked()
			h.mu.Unlock()
			return ch, unsubscribe, nil
		}
		if h.starting != nil {
			started := h.starting
			h.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-started:
			}
			h.mu.Lock()
			err := h.startErr
			h.mu.Unlock()
			if err != nil {
				return nil, nil, err
			}
			continue
		}

		started := make(chan struct{})
		h.starting = started
		h.startErr = nil
		h.mu.Unlock()

		conn, err := h.pool.Acquire(ctx)
		if err == nil {
			_, err = conn.Exec(ctx, `LISTEN qt_inbox`)
		}

		h.mu.Lock()
		h.startErr = err
		h.starting = nil
		close(started)
		if err != nil {
			h.mu.Unlock()
			if conn != nil {
				conn.Release()
			}
			return nil, nil, err
		}

		runCtx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		h.running = true
		h.generation++
		generation := h.generation
		ch, unsubscribe := h.addSubscriberLocked()
		h.mu.Unlock()

		go h.listen(runCtx, conn, generation)
		return ch, unsubscribe, nil
	}
}

func (h *sseHub) addSubscriberLocked() (<-chan inboxEvent, func()) {
	h.nextID++
	id := h.nextID
	ch := make(chan inboxEvent, 32)
	h.subscribers[id] = ch
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subscribers, id)
			if len(h.subscribers) == 0 && h.running {
				h.running = false
				if h.cancel != nil {
					h.cancel()
					h.cancel = nil
				}
			}
			h.mu.Unlock()
		})
	}
}

func (h *sseHub) listen(ctx context.Context, conn *pgxpool.Conn, generation uint64) {
	defer func() {
		_, _ = conn.Exec(context.Background(), `UNLISTEN qt_inbox`)
		conn.Release()

		h.mu.Lock()
		if h.generation == generation {
			h.running = false
			h.cancel = nil
			for id, ch := range h.subscribers {
				close(ch)
				delete(h.subscribers, id)
			}
		}
		h.mu.Unlock()
	}()

	pgConn := conn.Conn()
	for {
		notification, err := pgConn.WaitForNotification(ctx)
		if err != nil {
			return
		}
		var event inboxEvent
		if err := json.Unmarshal([]byte(notification.Payload), &event); err != nil || event.UserID == "" {
			continue
		}
		h.broadcast(generation, event)
	}
}

func (h *sseHub) broadcast(generation uint64, event inboxEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.running || h.generation != generation {
		return
	}
	for _, ch := range h.subscribers {
		select {
		case ch <- event:
		default:
			// Keep the newest state for a slow tab; unread count hydration repairs
			// any coalesced notification when the next frame arrives.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- event:
			default:
			}
		}
	}
}

// Stream serves the SSE channel backing the notification bell. Each connection
// subscribes to the process hub and only forwards payloads addressed to its user.
//
// The browser side is a plain EventSource; the first frame is a "ready" snapshot
// (unread count) so the badge paints correctly after reconnects, and comments
// keep proxies from idling the connection out.
func (s *Service) Stream(w http.ResponseWriter, r *http.Request) {
	a, ok := tenant.FromContext(r.Context())
	if !ok || a.UserID == "" {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	// The cap bounds local fan-out and response goroutines. Refusal is transient:
	// EventSource backs off and reconnects on its own.
	if s.sseLive.Add(1) > int64(s.cfg.Notify.SSEMaxStreams) {
		s.sseLive.Add(-1)
		w.Header().Set("Retry-After", "5")
		writeProblem(w, http.StatusServiceUnavailable, "stream_capacity", "stream capacity reached")
		return
	}
	defer s.sseLive.Add(-1)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProblem(w, http.StatusInternalServerError, "streaming_unsupported", "streaming unsupported")
		return
	}
	events, unsubscribe, err := s.sseHub.subscribe(r.Context())
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, "backend_unavailable", "backend unavailable")
		return
	}
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	// The router already sets Cache-Control: no-store on this route. Setting
	// it again would replace that single directive. Streams that are not
	// behind the router still need an explicit no-cache.
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // nginx: do not buffer this stream

	ctx := r.Context()
	send := func(event string, payload any) error {
		raw, _ := json.Marshal(payload)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	ping := func() error {
		if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	notifications := repo.NewNotify(s.pool)
	unread, _ := notifications.UnreadCount(ctx, a.TenantID, a.UserID)
	if err := send("ready", map[string]any{"unread": unread, "user_id": a.UserID}); err != nil {
		return
	}

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := ping(); err != nil {
				return
			}
		case payload, ok := <-events:
			if !ok {
				return // listener connection died; EventSource reconnects
			}
			if payload.UserID != a.UserID || (payload.TenantID != "" && payload.TenantID != a.TenantID) {
				continue
			}
			item, err := notifications.GetNotification(ctx, a.TenantID, a.UserID, payload.NotificationID)
			if err != nil {
				item = repo.Notification{
					ID: payload.NotificationID, Kind: payload.Kind, Title: payload.Title,
					Link: payload.Link, EntityType: payload.EntityType, EntityRef: payload.EntityRef,
				}
			}
			count, _ := notifications.UnreadCount(ctx, a.TenantID, a.UserID)
			if err := send("notification", map[string]any{"item": item, "unread": count}); err != nil {
				return
			}
			if item.EntityType != "" && item.EntityRef != "" {
				if err := send("entity_updated", map[string]any{
					"entity_type": item.EntityType,
					"entity_ref":  item.EntityRef,
					"entity_id":   item.EntityID,
				}); err != nil {
					return
				}
			}
		}
	}
}

// writeProblem renders an RFC 9457 body before any event-stream bytes.
// request_id is the correlation id the RequestID middleware already stored
// on the response (X-Request-Id). Call this before the stream starts.
func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	reqID := w.Header().Get("X-Request-Id")
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":       "https://quikticket.dev/errors/" + code,
		"title":      http.StatusText(status),
		"status":     status,
		"code":       code,
		"detail":     detail,
		"request_id": reqID,
	})
}
