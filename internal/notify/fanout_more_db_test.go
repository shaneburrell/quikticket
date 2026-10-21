package notify

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/repo"
)

// The Day-7 change fan-out contract in consumer-level tests (the Day-7 suites
// asserted the pre-computed payloads; nobody ran them through the consumer
// until now): kind mapping, recipient fan-out, malformed payload that must
// still consume cleanly, the catalog mirror, and the digest → delivery path
// ending in an honest "skipped" when SMTP is unset.

func TestFanoutChangeInboxDigestAndGuards(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	agent := e.users["agent"]
	nn := repo.NewNotify(e.pool)

	// in_app + email both on, daily digest → the fan-out should queue one
	// digest-channel delivery alongside the inbox row.
	if _, err := nn.UpsertPrefs(ctx, e.tenantID, agent, repo.Prefs{
		Channels: map[string]bool{"in_app": true, "email": true}, Digest: "daily",
	}); err != nil {
		t.Fatal(err)
	}

	insert := func(eventType, payload string) {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
			VALUES ($1, 'change', $2, $3, $4::jsonb)`,
			e.tenantID, uuid.NewString(), eventType, payload); err != nil {
			t.Fatal(err)
		}
	}
	insert("change.submitted", `{
		"change_id":"`+uuid.NewString()+`","number":"CHG-1001","title":"Firewall rule change",
		"detail":"window 02:00","recipients":["`+agent+`"]}`)
	// Structurally wrong payloads are part of the contract: a bad producer
	// must never wedge the consumer loop — the row consumes cleanly and
	// produces nothing. (Syntactically invalid JSON cannot even be stored —
	// jsonb itself refuses it.)
	insert("change.updated", `[1,2,3]`)
	insert("change.updated", `{"number":"CHG-1002","recipients":[]}`)

	if err := e.consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var kind, link string
	if err := e.pool.QueryRow(ctx, `
		SELECT kind, link FROM notifications WHERE tenant_id = $1 AND user_id = $2`,
		e.tenantID, agent).Scan(&kind, &link); err != nil {
		t.Fatalf("inbox row for agent: %v", err)
	}
	if kind != "approval_requested" {
		t.Errorf("change.submitted produced kind %q, want approval_requested", kind)
	}
	if link == "" || link[len(link)-len("/changes/CHG-1001"):] != "/changes/CHG-1001" {
		t.Errorf("link = %q, want .../changes/CHG-1001", link)
	}

	var digestQueued int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_deliveries
		WHERE tenant_id = $1 AND channel = 'email_digest' AND kind = 'approval_requested'`,
		e.tenantID).Scan(&digestQueued); err != nil {
		t.Fatal(err)
	}
	if digestQueued != 1 {
		t.Fatalf("digest deliveries queued = %d, want 1", digestQueued)
	}
	var consumed int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND processed_at IS NULL`, e.tenantID).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if consumed != 0 {
		t.Errorf("%d outbox rows still pending after consume", consumed)
	}

	// The digest is scheduled for the next digest hour; backdate it due and
	// let DeliverOnce batch it. With SMTP unset the honest outcome is a
	// skipped delivery, not a lost one.
	if _, err := e.pool.Exec(ctx, `
		UPDATE notification_deliveries SET next_attempt_at = now() - interval '1 hour'
		WHERE tenant_id = $1`, e.tenantID); err != nil {
		t.Fatal(err)
	}
	if err := e.consumer.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := e.pool.QueryRow(ctx, `
		SELECT status, coalesce(last_error, '') FROM notification_deliveries WHERE tenant_id = $1`, e.tenantID).
		Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "skipped" {
		t.Errorf("digest delivery status = %q, want skipped (SMTP unconfigured)", status)
	}
}

func TestFanoutCatalogKinds(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	req := e.users["requester"]
	nn := repo.NewNotify(e.pool)
	if _, err := nn.UpsertPrefs(ctx, e.tenantID, req, repo.Prefs{
		Channels: map[string]bool{"in_app": true}, Digest: "off",
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ event, wantKind string }{
		{"catalog.order_created", "order_requested"},
		{"catalog.order_approved", "order_approved"},
		{"catalog.order_rejected", "order_rejected"},
	}
	for _, c := range cases {
		payload, _ := json.Marshal(map[string]any{
			"order_id": uuid.NewString(), "number": "REQ-1001",
			"title": "New laptop", "detail": "14-inch", "recipients": []string{req},
		})
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
			VALUES ($1, 'catalog_order', $2, $3, $4)`,
			e.tenantID, uuid.NewString(), c.event, payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// If fan-out errored, ConsumeOnce logs and retries — the inbox assertion
	// below would just read "0 rows". Surface the outbox error directly so a
	// failure says why.
	var fbErr string
	var fbLeft int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*), coalesce(string_agg(last_error, '; '), '') FROM outbox_events
		WHERE tenant_id = $1 AND processed_at IS NULL`, e.tenantID).
		Scan(&fbLeft, &fbErr); err != nil {
		t.Fatal(err)
	}
	if fbLeft > 0 {
		t.Fatalf("%d catalog events unconsumed: %s", fbLeft, fbErr)
	}
	rows, err := e.pool.Query(ctx, `SELECT kind FROM notifications WHERE tenant_id = $1 ORDER BY kind`, e.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	rows.Close()
	want := map[string]bool{"order_approved": true, "order_rejected": true, "order_requested": true}
	if len(got) != 3 {
		t.Fatalf("got %d inbox rows (%v), want 3", len(got), got)
	}
	for _, k := range got {
		if !want[k] {
			t.Errorf("unexpected kind %q", k)
		}
	}
}

// The pure helpers around delivery retry math and error hygiene — cheap to pin.
func TestDeliveryHelpers(t *testing.T) {
	if backoff(1) >= backoff(3) {
		t.Error("backoff must grow with attempts")
	}
	if backoff(0) <= 0 {
		t.Error("backoff(0) must still wait something")
	}
	if got := sendErrSafe(nil); got != "" {
		t.Errorf("sendErrSafe(nil) = %q, want empty", got)
	}
	if got := sendErrSafe(json.Unmarshal([]byte("x"), &struct{}{})); got == "" {
		t.Error("sendErrSafe(err) must carry the message")
	}
}
