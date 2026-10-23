// Package worker runs background jobs: outbox delivery, SLA timers, digests and
// cleanup. It is safe to run many replicas: exactly one holds the Postgres advisory
// lock at a time, so Kubernetes can run 1-2 replicas without coordination services.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/config"
)

// advisoryLockKey arbitrates the leader. Fixed constant, distinct per subsystem.
const advisoryLockKey = int64(778811)

// Lane chooses which loop runs a job. Delivery and IMAP each have their own
// loop so a hung webhook or mailbox poll cannot stall SLA breach handling.
type Lane int

const (
	LaneMain Lane = iota
	LaneDelivery
	LaneIMAP
)

// Job is one unit of scheduled work.
type Job struct {
	Name    string
	Run     func(context.Context) error
	Every   time.Duration // zero runs on every tick (hourly automations are detected by name)
	Timeout time.Duration // zero uses the worker default
	Lane    Lane
}

type registeredJob struct {
	id      int
	name    string
	run     func(context.Context) error
	every   time.Duration
	timeout time.Duration
	lane    Lane
	ptr     uintptr
}

type advisoryLockSession interface {
	TryLock(context.Context) (bool, error)
	HoldsLock(context.Context) (bool, error)
	Unlock(context.Context) (bool, error)
	Release()
}

type pgAdvisoryLockSession struct {
	conn *pgxpool.Conn
}

func (s *pgAdvisoryLockSession) TryLock(ctx context.Context) (bool, error) {
	var ok bool
	err := s.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", advisoryLockKey).Scan(&ok)
	return ok, err
}

func (s *pgAdvisoryLockSession) HoldsLock(ctx context.Context) (bool, error) {
	var ok bool
	err := s.conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_locks
			WHERE locktype = 'advisory'
			  AND pid = pg_backend_pid()
			  AND classid = (($1::bigint >> 32) & 4294967295)::oid
			  AND objid = ($1::bigint & 4294967295)::oid
			  AND objsubid = 1
			  AND granted
		)`, advisoryLockKey).Scan(&ok)
	return ok, err
}

func (s *pgAdvisoryLockSession) Unlock(ctx context.Context) (bool, error) {
	var ok bool
	err := s.conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", advisoryLockKey).Scan(&ok)
	return ok, err
}

func (s *pgAdvisoryLockSession) Release() {
	s.conn.Release()
}

// Worker is the background job runner.
type Worker struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	// jobs run while this replica leads. Delivery and IMAP are split onto
	// their own loops; everything else shares the main tick.
	jobs []registeredJob
	// Hourly automations registered through SetJobs are recognized by name
	// so the 2-second tick cannot scan every tenant continuously. Each job
	// keeps its own last-run time.
	hourlyJobs map[uintptr]bool
	lastRun    map[int]time.Time
	nextID     int
	now        func() time.Time

	jobTimeout   time.Duration
	drainTimeout time.Duration
	isLeader     atomic.Bool
	scheduleMu   sync.Mutex

	acquireSession func(context.Context) (advisoryLockSession, error)
}

// SetJobs installs main-loop work (nil entries are ignored).
func (w *Worker) SetJobs(jobs ...func(context.Context) error) {
	for _, j := range jobs {
		w.Add(Job{Run: j})
	}
}

// Add registers one job. LaneDelivery and LaneIMAP run on their own loops.
func (w *Worker) Add(job Job) {
	if job.Run == nil {
		return
	}
	if w.hourlyJobs == nil {
		w.hourlyJobs = map[uintptr]bool{}
	}
	if w.lastRun == nil {
		w.lastRun = map[int]time.Time{}
	}
	w.nextID++
	ptr := reflect.ValueOf(job.Run).Pointer()
	reg := registeredJob{
		id:      w.nextID,
		name:    job.Name,
		run:     job.Run,
		every:   job.Every,
		timeout: job.Timeout,
		lane:    job.Lane,
		ptr:     ptr,
	}
	if reg.lane == LaneMain && reg.every == 0 && hourlyAutomationJob(job.Run) {
		w.hourlyJobs[ptr] = true
	}
	w.jobs = append(w.jobs, reg)
}

func hourlyAutomationJob(job func(context.Context) error) bool {
	fn := runtime.FuncForPC(reflect.ValueOf(job).Pointer())
	if fn == nil {
		return false
	}
	name := fn.Name()
	return strings.Contains(name, ".RunHourlyAutomations") ||
		strings.Contains(name, ".RunScheduledAutomations")
}

// New builds a worker. A zero job or drain timeout falls back to a bound
// that is long enough for one webhook attempt and a SIGTERM drain.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Worker {
	jobTimeout := 30 * time.Second
	drainTimeout := 60 * time.Second
	if cfg != nil && cfg.Worker.JobTimeout > 0 {
		jobTimeout = cfg.Worker.JobTimeout
	}
	if cfg != nil && cfg.Worker.DrainTimeout > 0 {
		drainTimeout = cfg.Worker.DrainTimeout
	}
	return &Worker{
		cfg: cfg, pool: pool, logger: logger.With("component", "worker"),
		hourlyJobs:   map[uintptr]bool{},
		lastRun:      map[int]time.Time{},
		now:          time.Now,
		jobTimeout:   jobTimeout,
		drainTimeout: drainTimeout,
		acquireSession: func(ctx context.Context) (advisoryLockSession, error) {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				return nil, err
			}
			return &pgAdvisoryLockSession{conn: conn}, nil
		},
	}
}

// Run blocks, holding leadership when possible and ticking jobs until ctx ends.
// On cancellation the in-flight tick finishes on a detached drain context.
// Run waits for every loop before returning, so the caller can close the pool
// after Run returns without cutting off that tick.
func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	for _, lane := range []Lane{LaneDelivery, LaneIMAP} {
		if len(w.jobsOn(lane)) == 0 {
			continue
		}
		wg.Add(1)
		go func(lane Lane) {
			defer wg.Done()
			w.laneLoop(ctx, lane)
		}(lane)
	}

	err := w.lead(ctx)
	// Stop lanes from starting another pass. Jobs already inside runJobs
	// hold a context detached from ctx, so this does not abort them.
	cancel()
	wg.Wait()
	return err
}

func (w *Worker) lead(ctx context.Context) error {
	session, err := w.acquireSession(ctx)
	if err != nil {
		return fmt.Errorf("worker: acquire conn: %w", err)
	}
	defer func() {
		if session != nil {
			session.Release()
		}
	}()

	leader := false
	ticker := time.NewTicker(w.cfg.Worker.Interval)
	defer ticker.Stop()

	w.logger.Info("worker starting", "interval", w.cfg.Worker.Interval.String())

	for {
		if session == nil {
			session, err = w.acquireSession(ctx)
			if err != nil {
				if ctx.Err() != nil {
					w.isLeader.Store(false)
					return ctx.Err()
				}
				w.logger.Error("advisory lock connection acquire failed", "err", err)
			}
		}
		if leader && session != nil {
			held, err := session.HoldsLock(ctx)
			if err != nil {
				w.logger.Error("advisory lock probe failed", "err", err)
				session.Release()
				session = nil
				leader = false
			} else if !held {
				w.logger.Warn("worker leadership lock lost")
				session.Release()
				session = nil
				leader = false
			}
		} else if session != nil {
			got, err := session.TryLock(ctx)
			if err != nil {
				w.logger.Error("advisory lock acquisition failed", "err", err)
				session.Release()
				session = nil
			} else if got {
				leader = true
				w.logger.Info("acquired worker leadership")
			}
		}
		w.isLeader.Store(leader)
		if leader {
			if err := w.tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
				w.logger.Error("tick failed", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			if leader && session != nil {
				if _, err := session.Unlock(context.WithoutCancel(ctx)); err != nil {
					w.logger.Warn("release advisory lock failed", "err", err)
				}
			}
			w.isLeader.Store(false)
			w.logger.Info("worker stopped")
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (w *Worker) laneLoop(ctx context.Context, lane Lane) {
	interval := w.cfg.Worker.Interval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if w.isLeader.Load() {
			if err := w.runJobs(ctx, w.jobsOn(lane)); err != nil && !errors.Is(err, context.Canceled) {
				w.logger.Error("lane tick failed", "lane", lane, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// tick runs one round of main-loop work. Domain jobs are added on their day; a
// broken email sender must not stop the outbox from draining.
func (w *Worker) tick(ctx context.Context) error {
	return w.runJobs(ctx, w.jobsOn(LaneMain))
}

func (w *Worker) jobsOn(lane Lane) []registeredJob {
	out := make([]registeredJob, 0, len(w.jobs))
	for _, job := range w.jobs {
		if job.lane == lane {
			out = append(out, job)
		}
	}
	return out
}

func (w *Worker) runJobs(ctx context.Context, jobs []registeredJob) error {
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	var (
		errs  []error
		drain context.Context
	)
	for _, job := range jobs {
		if !w.due(job, now) {
			continue
		}
		base := context.WithoutCancel(ctx)
		if ctx.Err() != nil {
			if drain == nil {
				var cancel context.CancelFunc
				drain, cancel = context.WithTimeout(context.WithoutCancel(ctx), w.drainTimeout)
				defer cancel()
			}
			base = drain
		}
		if base.Err() != nil {
			break
		}
		timeout := job.timeout
		if timeout <= 0 {
			timeout = w.jobTimeout
		}
		jobCtx, cancel := context.WithTimeout(base, timeout)
		err := job.run(jobCtx)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			name := job.name
			if name == "" {
				name = "job"
			}
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// due reports whether job should run at now and, when it should, records
// that time so the next call can honor the job's own interval. Jobs do not
// share one timestamp: two hourly jobs in the same tick both run.
func (w *Worker) due(job registeredJob, now time.Time) bool {
	every := job.every
	if every <= 0 && w.hourlyJobs[job.ptr] {
		every = time.Hour
	}
	if every <= 0 {
		return true
	}
	w.scheduleMu.Lock()
	defer w.scheduleMu.Unlock()
	if w.lastRun == nil {
		w.lastRun = map[int]time.Time{}
	}
	last := w.lastRun[job.id]
	if !last.IsZero() && now.Sub(last) < every {
		return false
	}
	w.lastRun[job.id] = now
	return true
}
