package notify

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// consumeOutbox drains this tenant's outbox without posting queued webhooks.
func consumeOutbox(e *env, ctx context.Context) {
	e.t.Helper()
	for pass := 0; pass < 10; pass++ {
		if err := e.consumer.ConsumeOnce(ctx); err != nil {
			e.t.Fatalf("consume: %v", err)
		}
		var left int
		if err := e.pool.QueryRow(ctx,
			`SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND processed_at IS NULL`, e.tenantID).Scan(&left); err != nil {
			e.t.Fatal(err)
		}
		if left == 0 {
			return
		}
	}
	e.t.Fatal("outbox never drained for this tenant")
}

func TestTransitionNotifiesWatchersAndParticipants(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tkt, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Badge reader dead", RequesterID: e.users["requester"],
		AssigneeID: e.users["agent"],
	})
	if err != nil {
		t.Fatal(err)
	}
	e.drain(ctx)
	if err := e.svc.Watch(e.as("watcher"), tkt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
		VALUES ($1, $2, $3, 'participant')`, e.tenantID, tkt.ID, e.users["admin"]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.Transition(e.as("agent"), tkt.ID, tickets.TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	consumeOutbox(e, ctx)

	for _, role := range []string{"watcher", "admin", "requester"} {
		items, _ := e.inboxOf(role)
		if !containsKind(items, "ticket_transitioned") {
			t.Fatalf("%s missing ticket_transitioned: %+v", role, items)
		}
	}
}

func TestMutedKindSkipsInboxAndEmail(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	muted := []string{"ticket_created"}
	if _, err := e.notify.SetPrefs(e.as("requester"), PrefsInput{
		Channels:   map[string]bool{"in_app": true, "email": true},
		MutedKinds: &muted,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Muted create", RequesterID: e.users["requester"],
	}); err != nil {
		t.Fatal(err)
	}
	consumeOutbox(e, ctx)
	items, _ := e.inboxOf("requester")
	if containsKind(items, "ticket_created") {
		t.Fatalf("muted kind still landed in the inbox: %+v", items)
	}
	var emails int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_deliveries
		WHERE tenant_id = $1 AND user_id = $2 AND kind = 'ticket_created'`,
		e.tenantID, e.users["requester"]).Scan(&emails); err != nil {
		t.Fatal(err)
	}
	if emails != 0 {
		t.Fatalf("muted kind still queued %d emails", emails)
	}
}

func TestProblemCreatedOwnerAndWebhooks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	nn := repo.NewNotify(e.pool)
	if _, err := nn.UpsertWebhookEndpoint(ctx, e.tenantID, "problems", "https://example.test/problems", "", "generic", []string{"problem.*"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := nn.UpsertWebhookEndpoint(ctx, e.tenantID, "exact-other", "https://example.test/other", "", "generic", []string{"problem.updated"}, true); err != nil {
		t.Fatal(err)
	}
	owner := e.users["agent"]
	reporter := e.users["requester"]
	insert := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
			VALUES ($1, 'problem', $2, 'problem.created', $3::jsonb)`,
			e.tenantID, uuid.NewString(), string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	insert(map[string]any{
		"id": uuid.NewString(), "number": "PROB-1001", "title": "Disk fills up",
		"recipients": []string{}, "owner_id": owner, "reporter": reporter,
	})
	insert(map[string]any{
		"id": uuid.NewString(), "number": "PROB-1002", "title": "Nobody named",
		"recipients": []string{},
	})
	consumeOutbox(e, ctx)

	if items, _ := e.inboxOf("agent"); !containsKind(items, "problem_updated") {
		t.Fatalf("owner was not notified: %+v", items)
	}
	if items, _ := e.inboxOf("requester"); !containsKind(items, "problem_updated") {
		t.Fatalf("reporter was not notified: %+v", items)
	}
	var starred, exact int
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM webhook_deliveries d
		JOIN webhook_endpoints e ON e.id = d.endpoint_id
		WHERE d.tenant_id = $1 AND e.name = 'problems' AND d.event_type = 'problem.created'`,
		e.tenantID).Scan(&starred); err != nil {
		t.Fatal(err)
	}
	if starred != 2 {
		t.Fatalf("problem.* webhooks = %d, want 2 (including the empty audience)", starred)
	}
	if err := e.pool.QueryRow(ctx, `
		SELECT count(*) FROM webhook_deliveries d
		JOIN webhook_endpoints e ON e.id = d.endpoint_id
		WHERE d.tenant_id = $1 AND e.name = 'exact-other'`, e.tenantID).Scan(&exact); err != nil {
		t.Fatal(err)
	}
	if exact != 0 {
		t.Fatalf("exact problem.updated endpoint received %d problem.created deliveries", exact)
	}
}

func TestSLAFanoutQueuesWebhooks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tkt, err := e.svc.Create(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Mail delayed", RequesterID: e.users["requester"],
	})
	if err != nil {
		t.Fatal(err)
	}
	e.drain(ctx)
	nn := repo.NewNotify(e.pool)
	if _, err := nn.UpsertWebhookEndpoint(ctx, e.tenantID, "sla-prefix", "https://example.test/sla", "", "generic", []string{"sla.*"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := nn.UpsertWebhookEndpoint(ctx, e.tenantID, "sla-exact", "https://example.test/breach", "", "generic", []string{"sla.breached"}, true); err != nil {
		t.Fatal(err)
	}
	for _, eventType := range []string{"sla.breached", "sla.warned"} {
		payload, _ := json.Marshal(map[string]any{
			"ticket_id": tkt.ID, "number": tkt.Number, "title": tkt.Title,
			"kind": "resolution", "policy": "default",
			"assignee_id": e.users["agent"], "requester_id": e.users["requester"],
		})
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
			VALUES ($1, 'sla', $2, $3, $4::jsonb)`, e.tenantID, tkt.ID, eventType, string(payload)); err != nil {
			t.Fatal(err)
		}
	}
	consumeOutbox(e, ctx)

	count := func(name, eventType string) int {
		t.Helper()
		var n int
		if err := e.pool.QueryRow(ctx, `
			SELECT count(*) FROM webhook_deliveries d
			JOIN webhook_endpoints ep ON ep.id = d.endpoint_id
			WHERE d.tenant_id = $1 AND ep.name = $2 AND d.event_type = $3`,
			e.tenantID, name, eventType).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count("sla-prefix", "sla.breached"); got != 1 {
		t.Fatalf("sla.* breach deliveries = %d, want 1", got)
	}
	if got := count("sla-prefix", "sla.warned"); got != 1 {
		t.Fatalf("sla.* warn deliveries = %d, want 1", got)
	}
	if got := count("sla-exact", "sla.breached"); got != 1 {
		t.Fatalf("exact breach deliveries = %d, want 1", got)
	}
	if got := count("sla-exact", "sla.warned"); got != 0 {
		t.Fatalf("exact sla.breached endpoint received %d warnings", got)
	}
}

func containsKind(items []repo.Notification, kind string) bool {
	for _, it := range items {
		if it.Kind == kind {
			return true
		}
	}
	return false
}
