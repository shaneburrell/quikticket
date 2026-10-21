package mcpsrv

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// The same permission walls, the same routing engine, the same inbox — reached
// through MCP instead of REST. If this file passes, an agent client can operate
// queues and notifications exactly as the token allows and not one bit more.

func TestMCPRoutingRulesLifecycle(t *testing.T) {
	e := newMCPEnv(t, "admin")

	var out ruleOut
	if text := e.callToolError("routing_rules_upsert", map[string]any{
		"name":    "broken",
		"actions": map[string]any{"assign": "astrology"},
	}); !strings.Contains(text, "assign") {
		t.Fatalf("bad strategy error should name the strategy, got: %s", text)
	}

	e.callTool("routing_rules_upsert", map[string]any{
		"name":        "vip-critical",
		"description": "critical incidents page the desk",
		"sort":        5,
		"conditions":  []map[string]any{{"field": "priority", "op": "in", "value": []string{"critical"}}},
		"actions":     map[string]any{"assign": "lead", "priority": "critical"},
	}, &out)
	if out.Rule.Name != "vip-critical" || out.Rule.Sort != 5 {
		t.Fatalf("rule: %+v", out.Rule)
	}

	var list rulesOut
	e.callTool("routing_rules_list", map[string]any{}, &list)
	if len(list.Rules) != 1 || list.Rules[0].ID != out.Rule.ID {
		t.Fatalf("list: %+v", list.Rules)
	}

	e.callTool("routing_rules_delete", map[string]any{"id": out.Rule.ID}, &okOut{})
	// NB: a fresh variable — empty results omit the field, so unmarshal cannot
	// clear a reused struct.
	var after rulesOut
	e.callTool("routing_rules_list", map[string]any{}, &after)
	if len(after.Rules) != 0 {
		t.Fatalf("rule survived delete: %+v", after.Rules)
	}
}

func TestMCPGroupsQueuesAndInbox(t *testing.T) {
	f := newMCPFixture(t)
	ctx := context.Background()

	// Org setup through the repository (there is deliberately no MCP write path
	// for groups/queues yet — rules are the agent-facing knob).
	rt := repo.NewRouting(f.pool)
	if _, err := rt.UpsertGroup(ctx, f.tenantID, "Net Ops", "", "round_robin", nil, true); err != nil {
		t.Fatal(err)
	}
	g, err := rt.GetGroup(ctx, f.tenantID, "Net Ops")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SetGroupMembers(ctx, f.tenantID, g.ID, map[string]string{f.agentID: "lead"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpsertQueue(ctx, f.tenantID, "net-q", "network work", g.ID, 10, true); err != nil {
		t.Fatal(err)
	}

	agent := f.session(t, "agent")
	var groups groupsOut
	agent.callTool("groups_list", map[string]any{"with_members": true}, &groups)
	if len(groups.Groups) != 1 || len(groups.Groups[0].Members) != 1 {
		t.Fatalf("groups: %s", marshal(t, groups))
	}
	if groups.Groups[0].Members[0].UserID != f.agentID {
		t.Fatalf("members: %+v", groups.Groups[0].Members)
	}

	var queues queuesOut
	agent.callTool("queues_list", map[string]any{}, &queues)
	if len(queues.Queues) != 1 || queues.Queues[0].Name != "net-q" {
		t.Fatalf("queues: %s", marshal(t, queues))
	}

	// requester cannot even read the org chart
	req := f.session(t, "requester")
	if text := req.callToolError("groups_list", map[string]any{}); !strings.Contains(text, "routing:read") {
		t.Fatalf("requester groups_list: %s", text)
	}

	// A rule + a create (both need manage rights the agent lacks): the ticket
	// lands in the queue and the assigned agent's inbox.
	adm := f.session(t, "admin")
	if text := agent.callToolError("routing_rules_upsert", map[string]any{
		"name": "nope", "actions": map[string]any{},
	}); !strings.Contains(text, "routing:manage") {
		t.Fatalf("agent must not manage rules: %s", text)
	}
	adm.callTool("routing_rules_upsert", map[string]any{
		"name":       "net-route",
		"conditions": []map[string]any{{"field": "category", "op": "eq", "value": "network"}},
		"actions":    map[string]any{"queue": "net-q", "group": "Net Ops", "assign": "round_robin"},
	}, &ruleOut{})

	var created ticketSummaryOut
	adm.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "VLAN misconfigured on floor 3", "category": "network",
	}, &created)
	if created.Queue != "net-q" || created.Group != "Net Ops" {
		t.Fatalf("MCP-created ticket not routed: %s", marshal(t, created))
	}

	var inbox searchOut
	agent.callTool("queue_my_inbox", map[string]any{}, &inbox)
	if len(inbox.Tickets) != 1 || inbox.Tickets[0].Number != created.Number {
		t.Fatalf("agent inbox: %s", marshal(t, inbox))
	}
	// the requester has no queue at all — their inbox is their own work only.
	// fresh variable: empty results omit the list (json omitempty).
	var reqInbox searchOut
	req.callTool("queue_my_inbox", map[string]any{}, &reqInbox)
	if len(reqInbox.Tickets) != 0 {
		t.Fatalf("requester inbox should be empty: %s", marshal(t, reqInbox))
	}
}

func TestMCPNotificationsAndPreferences(t *testing.T) {
	f := newMCPFixture(t)
	consumer := notify.NewConsumer(f.cfg, f.pool, testLogger())

	agent := f.session(t, "agent")
	var created ticketSummaryOut
	agent.callTool("ticket_create", map[string]any{
		"type": "incident", "title": "VPN keeps dropping",
		"requester_id": f.requesterID,
	}, &created)

	ctx := context.Background()
	if err := consumer.ConsumeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := consumer.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}

	req := f.session(t, "requester")
	var inbox inboxOut
	req.callTool("notifications_list", map[string]any{}, &inbox)
	if len(inbox.Items) != 1 || inbox.Unread != 1 {
		t.Fatalf("requester inbox: %s", marshal(t, inbox))
	}

	var ok okOut
	req.callTool("notifications_mark_read", map[string]any{"id": inbox.Items[0].ID}, &ok)
	if !ok.OK || ok.Marked != 1 {
		t.Fatalf("mark read: %+v", ok)
	}
	var unreadAgain inboxOut
	req.callTool("notifications_list", map[string]any{"unread_only": true}, &unreadAgain)
	if unreadAgain.Unread != 0 {
		t.Fatalf("badge should be clear: %s", marshal(t, unreadAgain))
	}

	// Preferences round-trip, including quiet hours — the shape the REST API validates.
	var prefs prefsOut
	req.callTool("notification_preferences_set", map[string]any{
		"channels":    map[string]bool{"in_app": true, "email": true},
		"digest":      "daily",
		"quiet_hours": map[string]string{"start": "22:00", "end": "07:00", "tz": "UTC"},
	}, &prefs)
	if prefs.Prefs.Digest != "daily" {
		t.Fatalf("prefs: %s", marshal(t, prefs))
	}
	req.callTool("notification_preferences_get", map[string]any{}, &prefs)
	if prefs.Prefs.Digest != "daily" || !prefs.Prefs.Channels["email"] {
		t.Fatalf("prefs read-back: %s", marshal(t, prefs))
	}
	if text := req.callToolError("notification_preferences_set", map[string]any{"digest": "weekly"}); text == "" {
		t.Fatal("bad digest must be refused")
	}

	// A scoped (read-only) token still sees its own inbox: personal data, not a privilege.
	scoped := f.session(t, "scoped")
	var scopedInbox inboxOut
	scoped.callTool("notifications_list", map[string]any{}, &scopedInbox)
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, _ := json.Marshal(v)
	return string(b)
}
