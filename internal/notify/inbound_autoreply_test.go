package notify

import (
	"strings"
	"testing"
)

func TestParseInboundFlagsAutoReplies(t *testing.T) {
	mail := func(hdrs string) []byte {
		return []byte("From: x@example.test\r\n" + hdrs +
			"Subject: Out of office\r\n\r\nI am on vacation until November.\r\n")
	}
	cases := []struct {
		hdrs string
		want bool
	}{
		{"Auto-Submitted: auto-replied\r\n", true},
		{"auto-submitted: Auto-Replied\r\n", true}, // case-insensitive header+value
		{"X-Autoreply: yes\r\n", true},
		{"X-Auto-Reply: yes\r\n", true},
		{"X-Autorespond: 1\r\n", true},
		{"Precedence: junk\r\n", true},
		{"Precedence: bulk\r\n", true},
		{"Precedence: auto-replied\r\n", true},
		{"Precedence: auto-reply\r\n", true},
		{"Precedence: auto_reply\r\n", true},
		{"Precedence: Auto-Reply\r\n", true},
		{"Precedence: list\r\n", false}, // mailing lists can be a real intake channel
		{"Auto-Submitted: no\r\n", false},
		{"X-Autoreply: no\r\n", false},
		// Outlook stamps this on ordinary mail. It means "do not autoreply
		// to me", not "this message is an autoreply".
		{"X-Auto-Response-Suppress: All\r\n", false},
		{"X-Auto-Response-Suppress: no\r\n", false},
		{"", false},
	}
	for i, c := range cases {
		in, err := ParseInbound(mail(c.hdrs))
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if in.IsAutoReply != c.want {
			t.Errorf("case %d (%q): IsAutoReply=%v want %v", i, c.hdrs, in.IsAutoReply, c.want)
		}
	}
}

func TestBuildMessageCarriesLoopGuards(t *testing.T) {
	msg := buildMessage("qt@example.test", "u@example.test", "hi", "body")
	for _, h := range []string{"Auto-Submitted: auto-replied", "Precedence: bulk"} {
		if !strings.Contains(msg, h+"\r\n") {
			t.Errorf("outbound mail missing %q:\n%s", h, msg)
		}
	}
	// Headers must end at the blank line before the body.
	if !strings.Contains(msg, "\r\n\r\nbody") {
		t.Errorf("malformed header/body boundary:\n%s", msg)
	}
}
