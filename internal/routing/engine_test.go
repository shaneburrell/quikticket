package routing

import (
	"encoding/json"
	"testing"
	"time"
)

func TestCurrentOnCall(t *testing.T) {
	base := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC) // a Monday
	raw, _ := json.Marshal(OnCall{Users: []string{"a", "b", "c"}, Rotate: "weekly", Anchor: "2026-01-05"})

	cases := []struct {
		name string
		now  time.Time
		want string
	}{
		{"anchor week", base, "a"},
		{"second week", base.Add(7 * 24 * time.Hour), "b"},
		{"wraps after three weeks", base.Add(21 * 24 * time.Hour), "a"},
		{"before anchor clamps to first", base.Add(-30 * 24 * time.Hour), "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CurrentOnCall(raw, tc.now); got != tc.want {
				t.Fatalf("CurrentOnCall(%v) = %q, want %q", tc.now, got, tc.want)
			}
		})
	}

	daily, _ := json.Marshal(OnCall{Users: []string{"x", "y"}, Rotate: "daily", Anchor: "2026-01-05"})
	if got := CurrentOnCall(daily, base.Add(24*time.Hour)); got != "y" {
		t.Fatalf("daily rotation: got %q want y", got)
	}
	if got := CurrentOnCall(nil, base); got != "" {
		t.Fatalf("empty rotation should return empty, got %q", got)
	}
	// A nonsense anchor must not panic; it lands on the first user.
	junk, _ := json.Marshal(OnCall{Users: []string{"solo"}, Anchor: "not-a-date"})
	if got := CurrentOnCall(junk, base); got != "solo" {
		t.Fatalf("junk anchor: got %q want solo", got)
	}
}

func TestValidateActions(t *testing.T) {
	ok := []Actions{
		{}, {Assign: "round_robin"}, {Assign: "least_loaded"}, {Assign: "on_call"},
		{Assign: "lead"}, {Assign: "keep"}, {Assign: "group_strategy"},
		{Priority: "critical"}, {Queue: "q", Group: "g"},
	}
	for _, a := range ok {
		if err := ValidateActions(a); err != nil {
			t.Fatalf("ValidateActions(%+v) = %v, want nil", a, err)
		}
	}
	bad := []Actions{
		{Assign: "vibes"}, {Priority: "nope"},
	}
	for _, a := range bad {
		if err := ValidateActions(a); err == nil {
			t.Fatalf("ValidateActions(%+v) = nil, want error", a)
		}
	}
}

func TestParseActionsTolerant(t *testing.T) {
	if got := ParseActions(json.RawMessage(`{oops`)); got.Assign != "" {
		t.Fatalf("corrupt JSON must decode to zero actions, got %+v", got)
	}
	got := ParseActions(json.RawMessage(`{"queue":"q","assign":"round_robin","fields":{"site":"apac"}}`))
	if got.Queue != "q" || got.Assign != "round_robin" || got.Fields["site"] != "apac" {
		t.Fatalf("unexpected parse: %+v", got)
	}
}
