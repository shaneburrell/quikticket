package notify

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shaneburrell/quikticket/internal/tickets"
)

// The SLA engine writes outbox rows; this test proves the consumer turns them
// into inbox entries for exactly the people who can still act.
func TestConsumerSLAFanout(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	tkt, err := e.svc.Create(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "VPN outage", Priority: "critical",
		Description: "vpn down again", RequesterID: e.users["requester"],
	})
	if err != nil {
		t.Fatal(err)
	}
	e.drain(ctx) // clear the creation notices so counts below are pure SLA signal

	emit := func(eventType string, assignee, requester string, escalate []string) {
		payload, _ := json.Marshal(map[string]any{
			"ticket_id": tkt.ID, "number": tkt.Number, "title": "VPN outage",
			"kind": "first_response", "policy": "crit",
			"due_at":            "2026-10-12T09:00:00Z",
			"assignee_id":       assignee,
			"requester_id":      requester,
			"escalate_user_ids": escalate,
		})
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
			VALUES ($1, 'sla', $2, $3, $4, '{}'::jsonb)`, e.tenantID, tkt.ID, eventType, payload); err != nil {
			t.Fatal(err)
		}
	}

	count := func(role, kind string) int {
		n := 0
		items, _ := e.inboxOf(role)
		for _, nn := range items {
			if nn.Kind == kind {
				n++
			}
		}
		return n
	}

	emit("sla.breached", e.users["agent"], e.users["requester"], []string{e.users["watcher"]})
	if err := e.consumer.ConsumeOnce(ctx); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if got := count("agent", "sla_breached"); got != 1 {
		t.Fatalf("assignee should hold the breach notice: %d", got)
	}
	if got := count("requester", "sla_breached"); got != 1 {
		t.Fatalf("requester deserves the honest delay notice: %d", got)
	}
	if got := count("watcher", "sla_escalated"); got != 1 {
		t.Fatalf("escalation team must be pulled in: %d", got)
	}

	emit("sla.warned", e.users["agent"], e.users["requester"], nil)
	if err := e.consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count("agent", "sla_warned"); got != 1 {
		t.Fatalf("warning must reach the assignee: %d", got)
	}
	if got := count("watcher", "sla_warned"); got != 0 {
		t.Fatalf("warnings without an escalation list must not invent one: %d", got)
	}
}
