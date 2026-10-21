package sla

import (
	"testing"
	"time"
)

func TestResumeWarnAfter(t *testing.T) {
	if got := warnDelayAfterResume(100, 50, 75); got != 25 {
		t.Fatalf("target 100, warn 75, remaining 50: warnAfter=%d, want 25", got)
	}
	if got := warnDelayAfterResume(100, 20, 75); got != 0 {
		t.Fatalf("target 100, warn 75, remaining 20: warnAfter=%d, want 0", got)
	}

	now := time.Date(2026, 10, 18, 15, 0, 0, 0, time.UTC)
	kept := time.Date(2026, 10, 18, 16, 30, 0, 0, time.UTC)
	warned := kept
	cal := AlwaysCalendar()
	got := resumeWarnAt(now, cal, 100, 50, 75, &warned, &kept)
	if !got.Equal(kept) {
		t.Fatalf("already-warned timer moved warn_at to %v, want %v", got, kept)
	}
	fresh := resumeWarnAt(now, cal, 100, 50, 75, nil, &kept)
	if fresh.Equal(kept) {
		t.Fatal("unwarned resume must schedule a new warn_at")
	}
	if want := cal.Advance(now, 25); !fresh.Equal(want) {
		t.Fatalf("unwarned warn_at=%v, want Advance(now, 25)=%v", fresh, want)
	}
	immediate := resumeWarnAt(now, cal, 100, 20, 75, nil, &kept)
	if want := cal.Advance(now, 0); !immediate.Equal(want) {
		t.Fatalf("past-threshold warn_at=%v, want Advance(now, 0)=%v", immediate, want)
	}
}
