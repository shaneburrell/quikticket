package notify

// Chat-platform fan-out: slack and msteams endpoints receive the human card,
// not the machine JSON — and when there is no human text (the actor was the
// only audience) they honestly fall back to the raw event rather than an
// empty card.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shaneburrell/quikticket/internal/tickets"
)

type chatSink struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (s *chatSink) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		s.mu.Lock()
		s.bodies = append(s.bodies, m)
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
}

func (s *chatSink) take(t *testing.T, want int) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bodies) != want {
		t.Fatalf("sink got %d deliveries, want %d: %v", len(s.bodies), want, s.bodies)
	}
	out := s.bodies
	s.bodies = nil
	return out
}

func TestChatPlatformWebhooks(t *testing.T) {
	e := newEnv(t)
	slack, teams := &chatSink{}, &chatSink{}
	slackSrv, teamsSrv := slack.server(), teams.server()
	defer slackSrv.Close()
	defer teamsSrv.Close()

	if _, err := e.notify.UpsertWebhook(e.as("admin"), "slack room", WebhookInput{
		URL: slackSrv.URL, Platform: "slack", Events: []string{"ticket.created"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.notify.UpsertWebhook(e.as("admin"), "teams room", WebhookInput{
		URL: teamsSrv.URL, Platform: "msteams", Events: []string{"ticket.created"},
	}); err != nil {
		t.Fatal(err)
	}

	// A ticket with a real second audience → human cards.
	if _, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Wireless keeps dropping", RequesterID: e.users["requester"],
	}); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())

	s := slack.take(t, 1)[0]
	text, _ := s["text"].(string)
	if text == "" {
		t.Fatalf("slack card missing text: %v", s)
	}
	for _, want := range []string{"*", "INC-", "Wireless keeps dropping", "/tickets/INC-"} {
		if !strings.Contains(text, want) {
			t.Fatalf("slack text %q missing %q", text, want)
		}
	}
	if _, raw := s["event"]; raw {
		t.Fatal("slack got the machine payload despite human text being available")
	}

	m := teams.take(t, 1)[0]
	if m["@type"] != "MessageCard" || m["title"] == "" {
		t.Fatalf("teams card shape: %v", m)
	}
	text, _ = m["text"].(string)
	if !strings.Contains(text, "Wireless keeps dropping") || !strings.Contains(text, "<br>") {
		t.Fatalf("teams text: %q", text)
	}
	actions, _ := m["potentialAction"].([]any)
	if len(actions) != 1 {
		t.Fatalf("teams actions: %v", m["potentialAction"])
	}
	target, _ := actions[0].(map[string]any)["target"].(string)
	if !strings.Contains(target, "/tickets/INC-") {
		t.Fatalf("teams open-url target: %q", target)
	}

	// No second audience (actor is the requester): no human text exists, so
	// the chat endpoint gets the raw event — the honest fallback, not an
	// empty card.
	if _, err := e.svc.Create(e.as("agent"), tickets.CreateInput{
		Type: "incident", Title: "Self-service only",
	}); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())
	s = slack.take(t, 1)[0]
	if s["event"] != "ticket.created" || s["text"] != nil {
		t.Fatalf("expected raw fallback payload, got %v", s)
	}
}
