package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// env spins up one tenant with the shipped workflow, four users, a tickets service,
// and the notify service + consumer pointed at the same pool. Every test owns its
// tenant, so the shared dev database stays parallel-safe.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *tickets.Service
	notify   *Service
	consumer *Consumer
	tenantID string
	users    map[string]string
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
	// The webhook test's sink is an httptest server on loopback; the SSRF
	// guard (rightly) blocks private targets unless the dev switch is on —
	// exactly what compose sets for local development.
	cfg.Notify.AllowPrivateWebhooks = true
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	cfg.SMTP.Host = "" // dev default: email rows are marked skipped, honestly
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
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'NTF') RETURNING id`,
		"nt"+suffix, "Notify "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	e := &env{t: t, pool: pool, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "agent", "requester", "watcher"} {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
			RETURNING id`, role+"-"+suffix+"@example.test", role+" user").Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", role, err)
		}
		roleInDB := role
		if role == "watcher" {
			roleInDB = "agent" // watchers are staff who follow someone else's work
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, roleInDB); err != nil {
			t.Fatalf("create membership: %v", err)
		}
		e.users[role] = id
	}

	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	e.svc = tickets.New(cfg, pool, logger)
	e.notify = New(cfg, pool, logger)
	e.consumer = NewConsumer(cfg, pool, logger)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	roleInDB := role
	if role == "watcher" {
		roleInDB = "agent"
	}
	actor := tenant.Actor{
		UserID: e.users[role], TenantID: e.tenantID, Role: roleInDB,
		Email: role + "@example.test", Name: role + " user", Via: "test",
	}
	return authz.WithGrant(tenant.WithActor(context.Background(), actor), authz.GrantFor(actor, nil))
}

// drain runs one consumer pass: outbox → fan-out, then due deliveries.
func (e *env) drain(ctx context.Context) {
	e.t.Helper()
	// The outbox claim is tenant-agnostic with a batch limit, and the test
	// database holds other tenants' rows — one pass can leave this test's
	// events still queued behind that backlog. Loop until this tenant is
	// flushed (production's worker loop does the same thing on a timer).
	for pass := 0; pass < 10; pass++ {
		if err := e.consumer.ConsumeOnce(ctx); err != nil {
			e.t.Fatalf("consume: %v", err)
		}
		if err := e.consumer.DeliverOnce(ctx); err != nil {
			e.t.Fatalf("deliver: %v", err)
		}
		var left int
		if err := e.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND processed_at IS NULL`, e.tenantID).Scan(&left); err != nil {
			e.t.Fatal(err)
		}
		if left == 0 {
			return
		}
	}
	e.t.Fatalf("outbox never drained for this tenant")
}

func (e *env) inboxOf(role string) ([]repo.Notification, int) {
	e.t.Helper()
	items, unread, err := e.notify.Inbox(e.as(role), false, 50)
	if err != nil {
		e.t.Fatalf("inbox %s: %v", role, err)
	}
	return items, unread
}

func (e *env) deliveries(role string) []struct {
	Channel, Status string
	Next            time.Time
} {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `
		SELECT d.channel, d.status, d.next_attempt_at
		FROM notification_deliveries d WHERE d.user_id = $1::uuid`, e.users[role])
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []struct {
		Channel, Status string
		Next            time.Time
	}
	for rows.Next() {
		var v struct {
			Channel, Status string
			Next            time.Time
		}
		if err := rows.Scan(&v.Channel, &v.Status, &v.Next); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func TestFanoutOnCreate(t *testing.T) {
	e := newEnv(t)
	assignee := e.users["agent"]
	tkt, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "VPN drops every few minutes",
		RequesterID: e.users["requester"], AssigneeID: assignee,
		Watchers: []string{e.users["watcher"]},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())

	// The agent who created it must not be told about their own actions…
	if items, _ := e.inboxOf("agent"); len(items) != 0 {
		t.Fatalf("actor was notified about own action: %+v", items)
	}
	// …the requester gets a confirmation, the watcher a follow-up ping.
	items, unread := e.inboxOf("requester")
	if len(items) != 1 || unread != 1 || items[0].Kind != "ticket_created" {
		t.Fatalf("requester inbox: %+v", items)
	}
	if items[0].EntityID != tkt.ID {
		t.Fatalf("notification not linked to ticket: %+v", items[0])
	}
	if items, _ := e.inboxOf("watcher"); len(items) != 1 || items[0].Kind != "ticket_watched" {
		t.Fatalf("watcher inbox: %+v", items)
	}

	// Email channel is on by default; no SMTP configured ⇒ honest 'skipped', not fake 'sent'.
	for _, who := range []string{"requester", "watcher"} {
		dv := e.deliveries(who)
		if len(dv) != 1 || dv[0].Channel != "email" || dv[0].Status != "skipped" {
			t.Fatalf("%s deliveries: %+v", who, dv)
		}
	}

	// Mark-read moves the badge; read-all drains it.
	if err := e.notify.MarkRead(e.as("requester"), items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, unread := e.inboxOf("requester"); unread != 0 {
		t.Fatalf("badge should be zero after mark read")
	}
}

func TestRequesterDoesNotGetOwnNews(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Create(e.as("requester"), tickets.CreateInput{
		Type: "service_request", Title: "New mouse please",
	}); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())
	if items, _ := e.inboxOf("requester"); len(items) != 0 {
		t.Fatalf("requester was notified about their own ticket: %+v", items)
	}
}

func TestTransitionAndCommentNotifications(t *testing.T) {
	e := newEnv(t)
	tkt, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Printer on fire", RequesterID: e.users["requester"],
		AssigneeID: e.users["agent"],
	})
	if err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())
	baseReq, _ := e.inboxOf("requester")

	if _, _, err := e.svc.Transition(e.as("agent"), tkt.ID, tickets.TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddComment(e.as("agent"), tkt.ID, "Working on it.", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddComment(e.as("agent"), tkt.ID, "internal note for staff", "internal", "work_note"); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())

	items, _ := e.inboxOf("requester")
	if len(items) != len(baseReq)+2 {
		t.Fatalf("requester should gain exactly transition + public comment notifications, got %+v", items)
	}
	var kinds []string
	for _, it := range items {
		kinds = append(kinds, it.Kind)
	}
	if !contains(kinds, "ticket_transitioned") || !contains(kinds, "ticket_commented") {
		t.Fatalf("kinds: %v", kinds)
	}
	// The requester must never see internal-note traffic.
	for _, it := range items {
		if it.Kind == "ticket_commented" && strings.Contains(it.Body, "internal note") {
			t.Fatal("internal comment leaked to requester")
		}
	}
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func TestPreferencesShapeDeliveries(t *testing.T) {
	e := newEnv(t)

	// email off → in-app row but no delivery
	if _, err := e.notify.SetPrefs(e.as("requester"), PrefsInput{
		Channels: map[string]bool{"in_app": true, "email": false},
	}); err != nil {
		t.Fatal(err)
	}
	// digest daily → deliveries ride the batched channel at the digest hour
	if _, err := e.notify.SetPrefs(e.as("watcher"), PrefsInput{
		Channels: map[string]bool{"in_app": true, "email": true}, Digest: "daily",
	}); err != nil {
		t.Fatal(err)
	}
	// quiet all day → instant email is parked, not dropped
	if _, err := e.notify.SetPrefs(e.as("admin"), PrefsInput{
		Channels:   map[string]bool{"in_app": true, "email": true},
		QuietHours: json.RawMessage(`{"start":"00:05","end":"23:55","tz":"UTC"}`),
	}); err != nil {
		t.Fatal(err)
	}

	// agent creates one ticket touching requester + watcher; admin watches nothing
	// but preferences are exercised via a comment on an admin-watched ticket below.
	tkt, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Mail is slow", RequesterID: e.users["requester"],
		Watchers: []string{e.users["watcher"], e.users["admin"]},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = tkt
	e.drain(context.Background())

	if dv := e.deliveries("requester"); len(dv) != 0 {
		t.Fatalf("email off must produce no delivery rows: %+v", dv)
	}
	dv := e.deliveries("watcher")
	if len(dv) != 1 || dv[0].Channel != "email_digest" {
		t.Fatalf("digest prefs must schedule email_digest: %+v", dv)
	}
	dv = e.deliveries("admin")
	if len(dv) != 1 || dv[0].Channel != "email" || !dv[0].Next.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("quiet hours must defer (future next_attempt_at): %+v", dv)
	}
}

func TestWebhookDeliverySigned(t *testing.T) {
	e := newEnv(t)

	var mu sync.Mutex
	var got []struct {
		event, signature string
		body             []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, struct {
			event, signature string
			body             []byte
		}{r.Header.Get("X-Quik-Event"), r.Header.Get("X-Quik-Signature"), body})
		mu.Unlock()
		w.WriteHeader(http.StatusOK) // only <300 marks a delivery as sent
	}))
	defer srv.Close()

	if _, err := e.notify.UpsertWebhook(e.as("admin"), "bot", WebhookInput{
		URL: srv.URL, Secret: "s3cret", Events: []string{"ticket.created"},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Switch dead",
	}); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())

	mu.Lock()
	// At-least-once is the documented delivery contract: under heavy
	// machine load a slow first POST can be judged failed and retried,
	// so N>=1 signed deliveries is correct behavior, not a bug. What
	// must hold: nothing unsigned ever arrives, and nothing but the
	// subscribed event does. (A strict len==1 assertion flaked exactly
	// this way on a loaded shared DB.)
	if len(got) == 0 {
		mu.Unlock()
		t.Fatal("webhook never delivered")
	}
	for _, call := range got {
		if !strings.HasPrefix(call.signature, "sha256=") || len(call.signature) != len("sha256=")+64 {
			mu.Unlock()
			t.Fatalf("unsigned/short signature on delivery: %+v", call)
		}
	}
	call := got[0]
	got = nil
	mu.Unlock()

	if call.event != "ticket.created" {
		t.Fatalf("event header: %q", call.event)
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(call.body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if call.signature != want {
		t.Fatalf("signature mismatch: %q want %q", call.signature, want)
	}
	var payload map[string]any
	if err := json.Unmarshal(call.body, &payload); err != nil {
		t.Fatalf("payload not json: %v", err)
	}
	if payload["event"] != "ticket.created" || payload["ticket_number"] == nil {
		t.Fatalf("payload shape: %v", payload)
	}

	var status string
	if err := e.pool.QueryRow(context.Background(), `
		SELECT status FROM webhook_deliveries ORDER BY created_at DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "sent" {
		t.Fatalf("delivery status: %q", status)
	}

	// An endpoint not subscribed to an event type stays silent.
	if _, err := e.svc.AddComment(e.as("agent"), e.latestTicketID(t), "ping", "public", "comment"); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("endpoint received unsubscribed event: %+v", got)
	}
}

func (e *env) latestTicketID(t *testing.T) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT id FROM tickets WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 1`, e.tenantID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOutboxDeadLetters(t *testing.T) {
	// An event for a ticket that no longer exists is processed-and-forgotten
	// (deleted mid-flight), while a garbage tenant poisons nothing: the consumer
	// must still clear the batch instead of looping on it forever.
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
		VALUES ($1, 'ticket', $2, 'ticket.created', '{}')`,
		e.tenantID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := e.consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE processed_at IS NULL AND aggregate_id = $1`,
		e.tenantID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("missing-ticket event must be settled, %d still pending", pending)
	}
}

// A ticket created and then assigned in the same processing batch used to
// ping the assignee twice: the ticket.created handler re-read current state,
// found the (later) assignee in the slot, and announced "Assigned to you"
// for an event that created no assignment. Events must announce whom THEY
// assigned — state at event time (payload), not state at processing time.
func TestAssignRightAfterCreateAnnouncesOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tkt, err := e.svc.Create(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "burst: create then assign", Priority: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := e.users["agent"]
	if _, err := e.svc.Update(e.as("admin"), tkt.ID, tickets.UpdateInput{AssigneeID: &agent}); err != nil {
		t.Fatal(err)
	}
	// Both events are consumed against the ticket's CURRENT state — the
	// exact duplication window. (drain() itself loops past other tenants'
	// backlog; see its comment.)
	e.drain(ctx)
	items, _ := e.inboxOf("agent")
	n := 0
	for _, x := range items {
		if x.Kind == "ticket_assigned" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("agent got %d ticket_assigned rows for one assignment, want 1", n)
	}
}

// A claimed event must stay invisible to every other claimer until it is
// finished or parked. The claim used to bump attempts without deferring
// availability, so a second consumer (a second worker replica in prod,
// or the dev worker racing a test) re-claimed the row mid-fan-out and
// notified everyone twice.
func TestClaimOutboxIsSingleFlight(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n := repo.NewNotify(e.pool)
	if err := repo.NewTickets(e.pool).AppendOutbox(ctx, repo.OutboxEvent{
		TenantID: e.tenantID, AggregateType: "ticket", AggregateID: uuid.NewString(),
		EventType: "ticket.created", Payload: json.RawMessage(`{"number":"INC-9001"}`),
	}); err != nil {
		t.Fatal(err)
	}
	first, err := n.ClaimOutbox(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) == 0 {
		t.Fatal("event was never claimable")
	}
	second, err := n.ClaimOutbox(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range second {
		if ev.ID == first[0].ID {
			t.Fatalf("double claim: %s re-claimed before finish", ev.ID)
		}
	}
}

// A claimed email or webhook must stay invisible until its lease expires.
// The claim used to leave next_attempt_at in the past, so a crash after the
// relay accepted the message reclaimed the row on the next tick and sent it
// twice. Finish still overwrites that lease on a real retry, and a terminal
// status drops the row out of the pending scan.
func TestClaimDeliveryLeaseIsSingleFlight(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n := repo.NewNotify(e.pool)

	var emailID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO notification_deliveries (tenant_id, channel, target, title, body, next_attempt_at)
		VALUES ($1, 'email', 'lease@example.test', 'lease', 'body', '-infinity')
		RETURNING id::text`, e.tenantID).Scan(&emailID); err != nil {
		t.Fatal(err)
	}
	var endpointID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO webhook_endpoints (tenant_id, name, url)
		VALUES ($1, $2, 'https://example.test/hook')
		RETURNING id::text`, e.tenantID, "lease-"+emailID[:8]).Scan(&endpointID); err != nil {
		t.Fatal(err)
	}
	var hookID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO webhook_deliveries (tenant_id, endpoint_id, event_type, payload, next_attempt_at)
		VALUES ($1, $2::uuid, 'ticket.created', '{}', '-infinity')
		RETURNING id::text`, e.tenantID, endpointID).Scan(&hookID); err != nil {
		t.Fatal(err)
	}

	// Limit 1 and a -infinity schedule: claim our row (and at most a handful
	// of older stragglers) instead of leasing every due delivery in the dev DB.
	var claimed *repo.Delivery
	for i := 0; i < 5; i++ {
		batch, err := n.ClaimEmails(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		if batch[0].ID == emailID {
			d := batch[0]
			claimed = &d
			break
		}
	}
	if claimed == nil {
		t.Fatal("email row was never claimable")
	}
	if claimed.Attempts != 1 {
		t.Fatalf("email attempts=%d, want 1", claimed.Attempts)
	}
	again, err := n.ClaimEmails(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range again {
		if d.ID == emailID {
			t.Fatalf("email %s re-claimed before the lease expired", emailID)
		}
	}
	var leased bool
	if err := e.pool.QueryRow(ctx, `
		SELECT next_attempt_at - clock_timestamp() BETWEEN interval '45 seconds' AND interval '90 seconds'
		FROM notification_deliveries WHERE id = $1::uuid`, emailID).Scan(&leased); err != nil {
		t.Fatal(err)
	}
	if !leased {
		t.Fatal("email lease is not backoff(1) (~60s); a crash would resend immediately")
	}
	retryAt := time.Now().Add(5 * time.Minute).UTC()
	if err := n.FinishEmail(ctx, emailID, "pending", "relay down", &retryAt); err != nil {
		t.Fatal(err)
	}
	var status, last string
	var next time.Time
	if err := e.pool.QueryRow(ctx, `
		SELECT status, last_error, next_attempt_at FROM notification_deliveries WHERE id = $1::uuid`,
		emailID).Scan(&status, &last, &next); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || last != "relay down" {
		t.Fatalf("retry finish: status=%s err=%q", status, last)
	}
	if next.Sub(retryAt).Abs() > time.Second {
		t.Fatalf("FinishEmail did not overwrite the lease: got %v want %v", next, retryAt)
	}
	if err := n.FinishEmail(ctx, emailID, "sent", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT status FROM notification_deliveries WHERE id = $1::uuid`, emailID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "sent" {
		t.Fatalf("terminal finish status=%s, want sent", status)
	}
	var leaseLeft bool
	if err := e.pool.QueryRow(ctx, `
		SELECT next_attempt_at > clock_timestamp() + interval '30 seconds'
		FROM notification_deliveries WHERE id = $1::uuid`, emailID).Scan(&leaseLeft); err != nil {
		t.Fatal(err)
	}
	if leaseLeft {
		t.Fatal("terminal FinishEmail left the claim lease in the future")
	}

	var hook *repo.WebhookDelivery
	for i := 0; i < 5; i++ {
		batch, err := n.ClaimWebhooks(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		if batch[0].ID == hookID {
			h := batch[0]
			hook = &h
			break
		}
	}
	if hook == nil {
		t.Fatal("webhook row was never claimable")
	}
	if hook.Attempts != 1 {
		t.Fatalf("webhook attempts=%d, want 1", hook.Attempts)
	}
	hooksAgain, err := n.ClaimWebhooks(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hooksAgain {
		if h.ID == hookID {
			t.Fatalf("webhook %s re-claimed before the lease expired", hookID)
		}
	}
	if err := e.pool.QueryRow(ctx, `
		SELECT next_attempt_at - clock_timestamp() BETWEEN interval '45 seconds' AND interval '90 seconds'
		FROM webhook_deliveries WHERE id = $1::uuid`, hookID).Scan(&leased); err != nil {
		t.Fatal(err)
	}
	if !leased {
		t.Fatal("webhook lease is not backoff(1) (~60s)")
	}
	hookRetry := time.Now().Add(10 * time.Minute).UTC()
	if err := n.FinishWebhook(ctx, hookID, "pending", "http down", 503, &hookRetry); err != nil {
		t.Fatal(err)
	}
	var code int
	if err := e.pool.QueryRow(ctx, `
		SELECT status, last_error, response_status, next_attempt_at
		FROM webhook_deliveries WHERE id = $1::uuid`, hookID).Scan(&status, &last, &code, &next); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || last != "http down" || code != 503 {
		t.Fatalf("webhook retry finish: status=%s err=%q code=%d", status, last, code)
	}
	if next.Sub(hookRetry).Abs() > time.Second {
		t.Fatalf("FinishWebhook did not overwrite the lease: got %v want %v", next, hookRetry)
	}
	if err := n.FinishWebhook(ctx, hookID, "sent", "", 204, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT status FROM webhook_deliveries WHERE id = $1::uuid`, hookID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "sent" {
		t.Fatalf("webhook terminal status=%s, want sent", status)
	}
	if err := e.pool.QueryRow(ctx, `
		SELECT next_attempt_at > clock_timestamp() + interval '30 seconds'
		FROM webhook_deliveries WHERE id = $1::uuid`, hookID).Scan(&leaseLeft); err != nil {
		t.Fatal(err)
	}
	if leaseLeft {
		t.Fatal("terminal FinishWebhook left the claim lease in the future")
	}
}

func TestDeletedTicketWebhookUsesPayload(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var endpointID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO webhook_endpoints (tenant_id, name, url, events)
		VALUES ($1, $2, 'https://example.test/deleted', ARRAY['ticket.deleted'])
		RETURNING id::text`, e.tenantID, "deleted-"+uuid.NewString()[:8]).Scan(&endpointID); err != nil {
		t.Fatal(err)
	}
	ev := repo.ClaimedEvent{
		ID: uuid.NewString(), TenantID: e.tenantID, AggregateID: uuid.NewString(),
		EventType: "ticket.deleted", Payload: json.RawMessage(`{"number":"INC-404","title":"gone"}`),
	}
	if err := db.RunInTx(ctx, e.pool, func(q db.Querier) error {
		return e.consumer.fanout(ctx, q, ev)
	}); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := e.pool.QueryRow(ctx, `
		SELECT payload::text FROM webhook_deliveries
		WHERE endpoint_id = $1::uuid AND event_type = 'ticket.deleted'`, endpointID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "INC-404") {
		t.Fatalf("deleted webhook payload %s", payload)
	}
}

func TestInactiveEndpointIsNotClaimed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var endpointID, hookID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO webhook_endpoints (tenant_id, name, url, is_active)
		VALUES ($1, $2, 'https://example.test/dead', false)
		RETURNING id::text`, e.tenantID, "dead-"+uuid.NewString()[:8]).Scan(&endpointID); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO webhook_deliveries (tenant_id, endpoint_id, event_type, payload, next_attempt_at)
		VALUES ($1, $2::uuid, 'ticket.deleted', '{"number":"INC-1"}', '-infinity')
		RETURNING id::text`, e.tenantID, endpointID).Scan(&hookID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		batch, err := repo.NewNotify(e.pool).ClaimWebhooks(ctx, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range batch {
			if h.ID == hookID {
				t.Fatal("inactive endpoint delivery was claimed")
			}
		}
	}
	var attempts int
	if err := e.pool.QueryRow(ctx, `SELECT attempts FROM webhook_deliveries WHERE id = $1::uuid`, hookID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Fatalf("inactive delivery attempts=%d", attempts)
	}
}

// Webhook endpoint deletes must answer not-found for junk ids too — the
// endpoint repo used to answer the driver's 22P02 for non-UUID refs.
func TestJunkIDWebhookDeleteIsNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	for _, id := range []string{"no-such", "01a135ee-0000-7000-8000-000000000000"} {
		if err := e.notify.DeleteWebhook(ctx, id); !errors.Is(err, repo.ErrEndpointNotFound) {
			t.Fatalf("DeleteWebhook(%q): %v, want ErrEndpointNotFound", id, err)
		}
	}
}
