package sla

import (
	"testing"
	"time"
)

func TestReactivateCompleted(t *testing.T) {
	responded := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		kind      string
		state     string
		event     string
		from      string
		to        string
		responded *time.Time
		want      bool
	}{
		{"reopen resolution", "resolution", "completed", "transition", "resolved", "open", nil, true},
		{"reopen from closed", "first_fix", "completed", "transition", "closed", "pending", nil, true},
		{"comment does not reopen", "resolution", "completed", "comment", "resolved", "open", nil, false},
		{"first response already given", "first_response", "completed", "transition", "resolved", "open", &responded, false},
		{"first response never given", "first_response", "completed", "transition", "canceled", "open", nil, true},
		{"still terminal", "resolution", "completed", "transition", "resolved", "closed", nil, false},
		{"not a completed timer", "resolution", "running", "transition", "resolved", "open", nil, false},
		{"not leaving a final status", "resolution", "completed", "transition", "pending", "open", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reactivateCompleted(tc.kind, tc.state, tc.event, tc.from, tc.to, tc.responded)
			if got != tc.want {
				t.Fatalf("reactivateCompleted() = %v, want %v", got, tc.want)
			}
		})
	}
}
