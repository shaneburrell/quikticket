package notify

import (
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestPushSMSChannelsNeedFlags(t *testing.T) {
	if err := (PrefsInput{Channels: map[string]bool{"push": true}}).Validate(nil); err == nil {
		t.Fatal("nil config must reject push")
	}
	if err := (PrefsInput{Channels: map[string]bool{"sms": false}}).Validate(nil); err == nil {
		t.Fatal("nil config must reject sms even when the toggle is off")
	}
	off := &config.Config{}
	if err := (PrefsInput{Channels: map[string]bool{"push": true}}).Validate(off); err == nil {
		t.Fatal("push flag off must reject")
	}
	if err := (PrefsInput{Channels: map[string]bool{"sms": true}}).Validate(off); err == nil {
		t.Fatal("sms flag off must reject")
	}
	off.Flags.NotifyPush = true
	if err := (PrefsInput{Channels: map[string]bool{"push": true, "sms": true}}).Validate(off); err == nil {
		t.Fatal("sms must stay rejected when only push is enabled")
	}
	off.Flags.NotifySMS = true
	if err := (PrefsInput{Channels: map[string]bool{"push": true, "sms": true, "in_app": true}}).Validate(off); err != nil {
		t.Fatal(err)
	}
}

func TestResolveMuted(t *testing.T) {
	stored := []string{"ticket_commented"}
	if got := resolveMuted(nil, stored); len(got) != 1 || got[0] != "ticket_commented" {
		t.Fatalf("omitted mutes: %v", got)
	}
	empty := []string{}
	if got := resolveMuted(&empty, stored); len(got) != 0 {
		t.Fatalf("explicit empty should clear, got %v", got)
	}
	raw := []string{" sla_warned ", "sla_warned", ""}
	got := resolveMuted(&raw, nil)
	if len(got) != 1 || got[0] != "sla_warned" {
		t.Fatalf("normalize: %v", got)
	}
	if kindMuted(nil, "ticket_created") {
		t.Fatal("empty mute list must mute nothing")
	}
	if !kindMuted([]string{"sla_warned"}, "sla_warned") {
		t.Fatal("listed kind must be muted")
	}
	if kindMuted([]string{"sla_warned"}, "sla_breached") {
		t.Fatal("other kinds stay on")
	}
}

func TestMergeUserIDs(t *testing.T) {
	got := mergeUserIDs([]string{"a", ""}, "a", " b ", "", "c")
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("merge: %#v", got)
	}
	if len(mergeUserIDs(nil)) != 0 {
		t.Fatal("empty audience")
	}
}

func TestEventPatternMatches(t *testing.T) {
	if !repo.EventPatternMatches(nil, "ticket.created") {
		t.Fatal("empty list subscribes to every event")
	}
	if !repo.EventPatternMatches([]string{}, "sla.breached") {
		t.Fatal("empty slice subscribes to every event")
	}
	if !repo.EventPatternMatches([]string{"ticket.created"}, "ticket.created") {
		t.Fatal("exact match")
	}
	if repo.EventPatternMatches([]string{"ticket.created"}, "ticket.updated") {
		t.Fatal("exact pattern must not prefix-match")
	}
	if repo.EventPatternMatches([]string{"sla.breach"}, "sla.breached") {
		t.Fatal("sla.breach must not match sla.breached")
	}
	if !repo.EventPatternMatches([]string{"ticket.*"}, "ticket.created") {
		t.Fatal("ticket.* must match ticket.created")
	}
	if !repo.EventPatternMatches([]string{"ticket.*", "sla.breached"}, "sla.breached") {
		t.Fatal("mixed list exact")
	}
	if repo.EventPatternMatches([]string{"ticket.*"}, "problem.created") {
		t.Fatal("ticket.* must not match problem.created")
	}
	if !repo.EventPatternMatches([]string{"*"}, "problem.created") {
		t.Fatal("star matches every event")
	}
}
