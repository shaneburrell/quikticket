package sla

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/repo"
)

// utcCal is the plain 8x5 08:00–17:00 UTC calendar used by most cases.
func utcCal(t *testing.T, excs ...Exception) *Calendar {
	t.Helper()
	raw := json.RawMessage(`{"mon":[{"start":"08:00","end":"17:00"}],
		"tue":[{"start":"08:00","end":"17:00"}],"wed":[{"start":"08:00","end":"17:00"}],
		"thu":[{"start":"08:00","end":"17:00"}],"fri":[{"start":"08:00","end":"17:00"}]}`)
	c, err := ParseCalendar("biz", "UTC", raw, excs)
	if err != nil {
		t.Fatalf("ParseCalendar: %v", err)
	}
	return c
}

func utc(y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, time.UTC)
}

func TestAdvance(t *testing.T) {
	c := utcCal(t)
	hr := int64(time.Hour / time.Millisecond)
	cases := []struct {
		name string
		from time.Time
		mins int64
		want time.Time
	}{
		{"mid-day", utc(2026, 10, 12, 9, 0), 240, utc(2026, 10, 12, 13, 0)},
		{"exact to close", utc(2026, 10, 9, 15, 0), 120, utc(2026, 10, 9, 17, 0)},
		{"weekend skipped", utc(2026, 10, 9, 15, 0), 240, utc(2026, 10, 12, 10, 0)},
		{"anchored on sunday", utc(2026, 10, 11, 23, 30), 240, utc(2026, 10, 12, 12, 0)},
		{"from before open", utc(2026, 10, 12, 6, 0), 60, utc(2026, 10, 12, 9, 0)},
		{"from after close", utc(2026, 10, 12, 19, 0), 60, utc(2026, 10, 13, 9, 0)},
		{"multi day", utc(2026, 10, 9, 16, 0), 600, utc(2026, 10, 12, 17, 0)},
		{"minute precision", utc(2026, 10, 12, 8, 0), 90, utc(2026, 10, 12, 9, 30)},
	}
	_ = hr
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := c.Advance(tc.from, tc.mins*60*1000)
			if !got.Equal(tc.want) {
				t.Fatalf("Advance(%v, %dmin) = %v, want %v", tc.from, tc.mins, got, tc.want)
			}
		})
	}
}

func TestAdvanceLunchBreak(t *testing.T) {
	raw := json.RawMessage(`{"mon":[{"start":"08:00","end":"12:00"},{"start":"13:00","end":"17:00"}]}`)
	c, err := ParseCalendar("split", "UTC", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Advance(utc(2026, 10, 12, 11, 30), 90*60*1000)
	if want := utc(2026, 10, 12, 14, 0); !got.Equal(want) {
		t.Fatalf("lunch must be skipped: got %v want %v", got, want)
	}
}

func TestAdvanceExceptions(t *testing.T) {
	t.Run("holiday off", func(t *testing.T) {
		c := utcCal(t, Exception{Day: "2026-10-12", Name: "holiday", Kind: "off"})
		got := c.Advance(utc(2026, 10, 9, 16, 0), 120*60*1000)
		if want := utc(2026, 10, 13, 9, 0); !got.Equal(want) {
			t.Fatalf("holiday Monday skipped: got %v want %v", got, want)
		}
	})
	t.Run("saturday work", func(t *testing.T) {
		hours := DayHours{"sat": []interval{{540, 780}}} // 09:00–13:00
		c := utcCal(t, Exception{Day: "2026-10-10", Name: "makeup day", Kind: "work", Hours: &hours})
		got := c.Advance(utc(2026, 10, 9, 16, 0), 8*60*60*1000)
		// 1h Fri + 4h Sat = 5h; remaining 3h lands Mon 11:00
		if want := utc(2026, 10, 12, 11, 0); !got.Equal(want) {
			t.Fatalf("Saturday shift counted: got %v want %v", got, want)
		}
	})
}

func TestBetween(t *testing.T) {
	c := utcCal(t)
	m, s := int64(time.Millisecond), int64(time.Second)
	cases := []struct {
		name   string
		a, b   time.Time
		wantMs int64
	}{
		{"inside a day", utc(2026, 10, 12, 9, 0), utc(2026, 10, 12, 11, 30), 150 * 60 * s / m},
		{"across weekend", utc(2026, 10, 9, 15, 0), utc(2026, 10, 12, 10, 0), 4 * time.Hour.Milliseconds()},
		{"non-working to non-working", utc(2026, 10, 10, 12, 0), utc(2026, 10, 11, 12, 0), 0},
		{"reversed", utc(2026, 10, 12, 12, 0), utc(2026, 10, 12, 10, 0), 0},
		{"includes partial edges", utc(2026, 10, 11, 23, 0), utc(2026, 10, 12, 9, 30), 90 * 60 * s / m},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.Between(tc.a, tc.b); got != tc.wantMs {
				t.Fatalf("Between(%v,%v) = %d ms, want %d", tc.a, tc.b, got, tc.wantMs)
			}
		})
	}
}

// Advance then Between must agree: whatever the worker computed as due_at,
// pausing must see as the remaining budget.
func TestAdvanceBetweenRoundTrip(t *testing.T) {
	c := utcCal(t)
	anchor := utc(2026, 10, 9, 16, 0)
	target := int64(6 * 60 * 60 * 1000) // 6 business hours
	due := c.Advance(anchor, target)
	// 1h Friday + 5h Monday → due Monday 13:00.
	if want := utc(2026, 10, 12, 13, 0); !due.Equal(want) {
		t.Fatalf("due = %v, want %v", due, want)
	}
	pauseAt := utc(2026, 10, 12, 9, 0)
	remaining := c.Between(pauseAt, due)
	if want := int64(4 * 60 * 60 * 1000); remaining != want {
		t.Fatalf("remaining after pause = %d, want %d", remaining, want)
	}
	// Resuming at Tuesday 08:00 must place the due exactly 4 business hours later.
	resume := utc(2026, 10, 13, 8, 0)
	due2 := c.Advance(resume, remaining)
	if want := utc(2026, 10, 13, 12, 0); !due2.Equal(want) {
		t.Fatalf("re-anchored due = %v, want %v", due2, want)
	}
}

func TestDSTStability(t *testing.T) {
	// Berlin switches to winter time on 2026-10-25 (Sunday). Wall-clock
	// commitments must not drift with the shift: Friday stays 08–17, Monday too.
	raw := json.RawMessage(`{"mon":[{"start":"08:00","end":"17:00"}],
		"fri":[{"start":"08:00","end":"17:00"}]}`)
	c, err := ParseCalendar("berlin", "Europe/Berlin", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	berlin, _ := time.LoadLocation("Europe/Berlin")
	// Friday 23 Oct (summer time) 16:00 local + 1 business hour → 17:00 local same day.
	from := time.Date(2026, 10, 23, 16, 0, 0, 0, berlin)
	got := c.Advance(from, 60*60*1000)
	if got.In(berlin).Hour() != 17 || got.In(berlin).Day() != 23 {
		t.Fatalf("summer-time advance drifted: %v", got.In(berlin))
	}
	// Monday 26 Oct (winter time) 08:00 local + 5.5h → 13:30 local.
	from = time.Date(2026, 10, 26, 8, 0, 0, 0, berlin)
	got = c.Advance(from, 330*60*1000)
	lt := got.In(berlin)
	if lt.Day() != 26 || lt.Hour() != 13 || lt.Minute() != 30 {
		t.Fatalf("winter-time advance drifted: %v", lt)
	}
}

func TestAlwaysCalendar(t *testing.T) {
	c := AlwaysCalendar()
	from := utc(2026, 10, 11, 23, 0) // a Sunday
	got := c.Advance(from, 30*60*1000)
	if !got.Equal(utc(2026, 10, 11, 23, 30)) {
		t.Fatalf("24x7 advance: %v", got)
	}
	if got := c.Between(utc(2026, 10, 10, 3, 0), utc(2026, 10, 10, 4, 0)); got != 3600*1000 {
		t.Fatalf("24x7 between: %d", got)
	}
}

func TestNextWork(t *testing.T) {
	c := utcCal(t)
	if got := c.NextWork(utc(2026, 10, 12, 10, 0)); !got.Equal(utc(2026, 10, 12, 10, 0)) {
		t.Fatalf("inside window must be unchanged, got %v", got)
	}
	if got := c.NextWork(utc(2026, 10, 9, 17, 30)); !got.Equal(utc(2026, 10, 12, 8, 0)) {
		t.Fatalf("after close Friday: %v", got)
	}
}

func TestCalendarValidation(t *testing.T) {
	if _, err := ParseCalendar("x", "Mars/Olympus", nil, nil); err == nil {
		t.Fatal("bad timezone must fail")
	}
	if _, err := ParseCalendar("x", "UTC", json.RawMessage(`{"monday":[{"start":"8:00","end":"17:00"}]}`), nil); err == nil {
		t.Fatal("bad weekday key must fail")
	}
	if _, err := ParseCalendar("x", "UTC", json.RawMessage(`{"mon":[{"start":"17:00","end":"08:00"}]}`), nil); err == nil {
		t.Fatal("inverted window must fail")
	}
	if _, err := ParseCalendar("x", "UTC", json.RawMessage(`{"mon":[{"start":"08:00","end":"12:00"},{"start":"11:00","end":"13:00"}]}`), nil); err == nil {
		t.Fatal("overlap must fail")
	}
	if _, err := ParseCalendar("x", "UTC", nil, []Exception{{Day: "not-a-date"}}); err == nil {
		t.Fatal("bad exception day must fail")
	}
	if _, err := ParseCalendar("x", "UTC", json.RawMessage(`{"mon":[{"start":"09:00","end":"17:00"}]}`), []Exception{{
		Day: "2026-01-01", Kind: "work",
	}}); err == nil {
		t.Fatal("work exception without hours must fail")
	}
	bad, err := toExcs([]repo.CalendarDay{{
		Day: "2026-01-01", Kind: "work", Hours: json.RawMessage(`{"mon":[{"start":"25:00","end":"26:00"}]}`),
	}})
	if err == nil || bad != nil {
		t.Fatal("invalid exception hours must be rejected")
	}
}

func TestEmptyCalendarIs24x7(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`{}`), json.RawMessage(`null`)} {
		c, err := ParseCalendar("empty", "America/New_York", raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Date(2026, 1, 4, 3, 0, 0, 0, c.Loc) // Sunday
		got := c.Advance(start, 60*60*1000)
		if !got.Equal(start.Add(time.Hour)) {
			t.Fatalf("empty hours %s must be 24x7, got %v", raw, got)
		}
	}
}
