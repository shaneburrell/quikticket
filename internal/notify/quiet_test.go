package notify

import (
	"testing"
	"time"
)

func TestQuietNextActiveCrossesDST(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	q := Quiet{Start: "22:00", End: "07:00", TZ: "America/New_York"}

	// Ordinary day: 23:30 EDT inside the window → 07:00 next local morning.
	now := time.Date(2026, 10, 20, 23, 30, 0, 0, ny)
	got := q.NextActive(now).In(ny)
	if got.Day() != 21 || got.Hour() != 7 {
		t.Fatalf("ordinary day: got %v, want Oct 21 07:00 local", got)
	}

	// Fall-back night 2026-10-31→11-01 is 25 real hours. A deferral from
	// 23:30 EDT must still land at 07:00 LOCAL on Nov 1 — not "+24h real",
	// which would wake the user at 06:00 on their wall clock.
	now = time.Date(2026, 10, 31, 23, 30, 0, 0, ny)
	got = q.NextActive(now).In(ny)
	if got.Day() != 1 || got.Hour() != 7 {
		t.Fatalf("fall-back night: got %v, want Nov 1 07:00 local", got)
	}
	if got.Format("MST") == "" { // sanity only; the assertion above is the contract
		t.Fatal("unreachable")
	}

	// InQuiet must also agree across the transition: 01:30 of the repeated
	// hour (first occurrence, EDT) is inside 22:00→07:00.
	early := time.Date(2026, 11, 1, 1, 30, 0, 0, time.FixedZone("EDT", -4*3600))
	if !q.InQuiet(early) {
		t.Error("repeated 01:30 must be quiet")
	}
}

func TestNextDigestInUsesTenantZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-01-15 12:30 UTC is 07:30 EST. The next 08:00 local is 13:00 UTC.
	now := time.Date(2026, 1, 15, 12, 30, 0, 0, time.UTC)
	got := NextDigestIn(now, 8, ny)
	want := time.Date(2026, 1, 15, 13, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("NextDigestIn = %v, want %v", got, want)
	}
}
