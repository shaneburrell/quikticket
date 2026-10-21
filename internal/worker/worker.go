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
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/config"
)

// advisoryLockKey arbitrates the leader. Fixed constant, distinct per subsystem.
const advisoryLockKey = int64(778811)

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
	// jobs run in order on every tick while this replica leads. The cli wires the
	// notification consumer here; future days append SLA and digest jobs.
	jobs []func(context.Context) error
	// Hourly automations share the normal job registration API, but are
	// identified once at registration so the 2-second worker tick cannot run
	// a full tenant scan continuously.
	hourlyJobs           map[uintptr]bool
	lastHourlyAutomation time.Time
	now                  func() time.Time

	acquireSession func(context.Context) (advisoryLockSession, error)
}

// SetJobs installs the tick worklist (nil entries are ignored).
func (w *Worker) SetJobs(jobs ...func(context.Context) error) {
	if w.hourlyJobs == nil {
		w.hourlyJobs = map[uintptr]bool{}
	}
	for _, j := range jobs {
		if j != nil {
			w.jobs = append(w.jobs, j)
			if hourlyAutomationJob(j) {
				w.hourlyJobs[reflect.ValueOf(j).Pointer()] = true
			}
		}
	}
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

// New builds a worker.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Worker {
	return &Worker{
		cfg: cfg, pool: pool, logger: logger.With("component", "worker"),
		hourlyJobs: map[uintptr]bool{},
		now:        time.Now,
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
func (w *Worker) Run(ctx context.Context) error {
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
			w.logger.Info("worker stopped")
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// tick runs one round of scheduled work. Domain jobs are added on their day; the
// heartbeat keeps a cheap signal that leadership is alive.
func (w *Worker) tick(ctx context.Context) error {
	// Day 5: SLA timers join this list. Run every job even if one fails: a broken
	// email sender must not stop the outbox from draining.
	var errs []error
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	for _, job := range w.jobs {
		if w.hourlyJobs[reflect.ValueOf(job).Pointer()] {
			if !w.lastHourlyAutomation.IsZero() && now.Sub(w.lastHourlyAutomation) < time.Hour {
				continue
			}
			w.lastHourlyAutomation = now
		}
		if err := job(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return ctx.Err()
}
