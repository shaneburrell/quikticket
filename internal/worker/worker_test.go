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

func TestHourlyJobsDoNotShareATimestamp(t *testing.T) {
	cfg := &config.Config{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(cfg, nil, logger)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }

	var first, second atomic.Int32
	w.Add(Job{Name: "a", Every: time.Hour, Run: func(context.Context) error {
		first.Add(1)
		return nil
	}})
	w.Add(Job{Name: "b", Every: time.Hour, Run: func(context.Context) error {
		second.Add(1)
		return nil
	}})

	if err := w.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("same tick ran hourly jobs %d and %d, want both", first.Load(), second.Load())
	}
	now = now.Add(time.Hour)
	if err := w.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Load() != 2 || second.Load() != 2 {
		t.Fatalf("after an hour jobs ran %d and %d, want 2 each", first.Load(), second.Load())
	}
}

func TestShutdownDrainsInFlightJob(t *testing.T) {
	cfg := &config.Config{}
	cfg.Worker.Interval = time.Hour
	cfg.Worker.JobTimeout = time.Second
	cfg.Worker.DrainTimeout = time.Second
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(cfg, nil, logger)
	w.acquireSession = func(context.Context) (advisoryLockSession, error) {
		return &fakeAdvisoryLockSession{tryResult: true, held: true}, nil
	}

	started := make(chan struct{})
	finished := make(chan struct{})
	w.SetJobs(func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
			close(finished)
			return nil
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("job never started")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("in-flight job was cancelled instead of drained")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after the drain")
	}
}

func TestDeliveryLaneDoesNotBlockMainTick(t *testing.T) {
	cfg := &config.Config{}
	cfg.Worker.Interval = 5 * time.Millisecond
	cfg.Worker.JobTimeout = 5 * time.Second
	cfg.Worker.DrainTimeout = 2 * time.Second
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(cfg, nil, logger)
	w.acquireSession = func(context.Context) (advisoryLockSession, error) {
		return &fakeAdvisoryLockSession{tryResult: true, held: true}, nil
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var delivered atomic.Bool
	w.Add(Job{Name: "notify.deliver", Lane: LaneDelivery, Run: func(ctx context.Context) error {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		delivered.Store(true)
		return nil
	}})
	var mainRuns atomic.Int32
	w.SetJobs(func(context.Context) error {
		mainRuns.Add(1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("delivery lane never started")
	}
	deadline := time.After(2 * time.Second)
	for mainRuns.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("main tick ran %d times while delivery was blocked", mainRuns.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if delivered.Load() {
		t.Fatal("delivery finished while the test still held it")
	}
	close(release)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
}
