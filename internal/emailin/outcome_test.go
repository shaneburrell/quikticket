package emailin

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestInvalidUTF8MessageIDSurvivesParse(t *testing.T) {
	raw := []byte("From: a@example.test\r\n" +
		"Message-Id: <bad\xff@example.test>\r\n" +
		"Subject: will not commit\r\n\r\nbody\r\n")
	msg, err := parseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if msg.from == "" || msg.isAutoReply {
		t.Fatalf("parsed %+v, want a normal message whose ledger insert can fail", msg)
	}
	if !strings.Contains(msg.messageID, "\xff") {
		t.Fatalf("message id %q dropped the invalid byte; the insert would commit", msg.messageID)
	}
}

func TestSeenAfterIngest(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"ticket created or deliberate no-op", nil, true},
		{"poison failure committed", fmt.Errorf("emailin: no sender: %w", errFailureRecorded), true},
		{"store write failed", errors.New("emailin: ledger insert: connection refused"), false},
		{"invalid utf-8 stays unseen", errInvalidUTF8, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := seenAfterIngest(tc.err); got != tc.want {
				t.Fatalf("seenAfterIngest(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
