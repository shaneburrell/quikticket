package sla

import (
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/clock"
)

func TestFailureBackoff(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	clk := clock.Fixed{T: now}
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{attempts: 0, want: 30 * time.Second},
		{attempts: 1, want: 60 * time.Second},
		{attempts: 2, want: 120 * time.Second},
		{attempts: 6, want: 1920 * time.Second},
		{attempts: 9, want: 1920 * time.Second},
		{attempts: -1, want: 30 * time.Second},
	}
	for _, tc := range cases {
		if got := FailureBackoff(tc.attempts); got != tc.want {
			t.Fatalf("attempts %d: backoff %s, want %s", tc.attempts, got, tc.want)
		}
		got := NextFailureAt(clk.Now(), tc.attempts)
		if !got.Equal(now.UTC().Add(tc.want)) {
			t.Fatalf("attempts %d: next %s, want %s", tc.attempts, got, now.Add(tc.want))
		}
	}
}
