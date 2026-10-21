package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/config"
)

type fakeAdvisoryLockSession struct {
	tryResult bool
	held      bool

	tryCalled   chan struct{}
	probeCalled chan struct{}
	allowProbe  <-chan struct{}
	tryOnce     sync.Once
	probeOnce   sync.Once
	releases    atomic.Int32
	unlocks     atomic.Int32
}

type hourlyAutomationProbe struct {
	runs atomic.Int32
}

func (p *hourlyAutomationProbe) RunHourlyAutomations(context.Context) error {
	p.runs.Add(1)
	return nil
}

func (s *fakeAdvisoryLockSession) TryLock(context.Context) (bool, error) {
	if s.tryCalled != nil {
		s.tryOnce.Do(func() { close(s.tryCalled) })
	}
	return s.tryResult, nil
}

func (s *fakeAdvisoryLockSession) HoldsLock(ctx context.Context) (bool, error) {
	if s.probeCalled != nil {
		s.probeOnce.Do(func() { close(s.probeCalled) })
	}
	if s.allowProbe != nil {
		select {
		case <-s.allowProbe:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return s.held, nil
}

func (s *fakeAdvisoryLockSession) Unlock(context.Context) (bool, error) {
	s.unlocks.Add(1)
	return true, nil
}

func (s *fakeAdvisoryLockSession) Release() {
	s.releases.Add(1)
}

func TestRunStopsJobsWhenLeadershipLockIsLost(t *testing.T) {
	cfg := &config.Config{}
	cfg.Worker.Interval = time.Millisecond
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	allowProbe := make(chan struct{})
	first := &fakeAdvisoryLockSession{
		tryResult:   true,
		held:        false,
		probeCalled: make(chan struct{}),
		allowProbe:  allowProbe,
	}
	second := &fakeAdvisoryLockSession{
		tryResult: false,
		tryCalled: make(chan struct{}),
	}

	var acquireCalls atomic.Int32
	w := New(cfg, nil, logger)
	w.acquireSession = func(context.Context) (advisoryLockSession, error) {
		if acquireCalls.Add(1) == 1 {
			return first, nil
		}
		return second, nil
	}

	firstRun := make(chan struct{})
	var firstRunOnce sync.Once
	var runs atomic.Int32
	w.SetJobs(func(context.Context) error {
		runs.Add(1)
		firstRunOnce.Do(func() { close(firstRun) })
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	select {
	case <-firstRun:
	case <-time.After(time.Second):
		t.Fatal("leader never ran its first job")
	}
	select {
	case <-first.probeCalled:
	case <-time.After(time.Second):
		t.Fatal("leader lock was not probed on the next tick")
	}
	close(allowProbe)
	select {
	case <-second.tryCalled:
	case <-time.After(time.Second):
		t.Fatal("worker did not discard the lost session and try a new one")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}

	if got := runs.Load(); got != 1 {
		t.Fatalf("jobs ran %d times; lost leader must stop after the first tick", got)
	}
	if got := first.releases.Load(); got != 1 {
		t.Fatalf("lost lock session released %d times, want once", got)
	}
	if got := first.unlocks.Load(); got != 0 {
		t.Fatalf("worker tried to unlock a session that no longer held the lock (%d calls)", got)
	}
}

func TestTickGatesHourlyAutomations(t *testing.T) {
	cfg := &config.Config{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(cfg, nil, logger)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }

	hourly := &hourlyAutomationProbe{}
	var frequent atomic.Int32
	w.SetJobs(hourly.RunHourlyAutomations, func(context.Context) error {
		frequent.Add(1)
		return nil
	})

	if err := w.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(59 * time.Minute)
	if err := w.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := w.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := hourly.runs.Load(); got != 2 {
		t.Fatalf("hourly automation ran %d times, want 2", got)
	}
	if got := frequent.Load(); got != 3 {
		t.Fatalf("frequent job ran %d times, want every tick", got)
	}
}
