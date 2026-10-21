package sla

import (
	"encoding/json"
	"testing"
	"time"
)

// DST transition days are where wall-clock commitments prove real or drift.
// The engine's contract (see TestDSTStability): working hours are wall-clock
// promises. Advancing N business minutes must land N wall-clock minutes into
// the working windows — even when the day itself is 23 or 25 real hours.

func TestAdvanceAcrossDSTTransitions(t *testing.T) {
	raw := json.RawMessage(`{"sun":[{"start":"09:00","end":"17:00"}],"mon":[{"start":"09:00","end":"17:00"}]}`)
	c, err := ParseCalendar("ny", "America/New_York", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	ny, _ := time.LoadLocation("America/New_York")
	h := func(n int64) int64 { return n * 60 * 60 * 1000 }

	t.Run("fall-back day is 25 real hours", func(t *testing.T) {
		// Sun 2026-11-01: clocks go back at 05:00 UTC. 09:30 is unambiguous.
		from := time.Date(2026, 11, 1, 9, 30, 0, 0, ny)
		got := c.Advance(from, h(4)).In(ny)
		if got.Day() != 1 || got.Hour() != 13 || got.Minute() != 30 {
			t.Fatalf("fall-back due drifted: %v, want Sun 13:30", got)
		}
		// Between must agree with Advance on the same wall-clock axis.
		if ms := c.Between(from, got); ms != h(4) {
			t.Fatalf("Between disagrees with Advance: %d ms, want %d", ms, h(4))
		}
	})

	t.Run("spring-forward day is 23 real hours", func(t *testing.T) {
		// Sun 2026-03-08: clocks jump at 02:00, before the window opens.
		from := time.Date(2026, 3, 8, 9, 30, 0, 0, ny)
		got := c.Advance(from, h(4)).In(ny)
		if got.Day() != 8 || got.Hour() != 13 || got.Minute() != 30 {
			t.Fatalf("spring due drifted: %v, want Sun 13:30", got)
		}
		if ms := c.Between(from, got); ms != h(4) {
			t.Fatalf("Between disagrees with Advance: %d ms, want %d", ms, h(4))
		}
	})

	t.Run("crossing out of a transition day", func(t *testing.T) {
		// Sun 15:00 of the fall-back day + 4h: 2h left in Sunday, 2h Monday.
		from := time.Date(2026, 11, 1, 15, 0, 0, 0, ny)
		got := c.Advance(from, h(4)).In(ny)
		if got.Weekday() != time.Monday || got.Day() != 2 || got.Hour() != 11 {
			t.Fatalf("cross-day due wrong: %v, want Mon 11:00", got)
		}
	})

	t.Run("NextWork before the window on a transition day", func(t *testing.T) {
		// 07:00 EST on the fall-back Sunday: next working instant is 09:00
		// the same day — not shifted by the extra hour already burned.
		from := time.Date(2026, 11, 1, 7, 0, 0, 0, ny)
		got := c.NextWork(from).In(ny)
		if got.Day() != 1 || got.Hour() != 9 {
			t.Fatalf("NextWork drifted: %v, want Sun 09:00", got)
		}
	})
}
