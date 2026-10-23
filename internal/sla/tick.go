package sla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// TickOnce is the worker's SLA job: warnings first (they still have time to
// matter), then breaches. Every action is transactional and guarded, so a
// second replica (or a re-run after a crash) cannot double-fire: the claims use
// SKIP LOCKED and the stamps use WHERE-clause guards.
func (s *Service) TickOnce(ctx context.Context) error {
	if err := s.warnPass(ctx); err != nil {
		return err
	}
	return s.breachPass(ctx)
}

func (s *Service) warnPass(ctx context.Context) error {
	batch := s.cfg.Worker.BatchSize
	if batch <= 0 {
		batch = 50
	}
	candidates, err := s.repo(ctx).ClaimWarnings(ctx, batch)
	if err != nil {
		return fmt.Errorf("sla: claim warnings: %w", err)
	}
	for _, t := range candidates {
		timer := t
		err := db.RunInTenantTx(ctx, s.pool, timer.TenantID, func(ctx context.Context, q db.Querier) error {
			r := repo.NewSLA(q)
			now := s.clock.Now()
			if err := r.MarkTimerWarned(ctx, timer.ID, now); err != nil {
				if errors.Is(err, repo.ErrSLATimerNotFound) {
					return nil // raced with completion; nothing to warn about
				}
				return err
			}
			if err := r.AddEvent(ctx, timer.TenantID, timer.TicketID, timer.ID, timer.PolicyName, timer.Kind, "warned", nil); err != nil {
				return err
			}
			return r.EmitOutbox(ctx, timer.TenantID, timer.TicketID, "sla.warned", s.timerPayload(timer))
		})
		if err != nil {
			s.deferTimer(ctx, timer.TenantID, timer.ID, err)
		}
	}
	return nil
}

func (s *Service) breachPass(ctx context.Context) error {
	batch := s.cfg.Worker.BatchSize
	if batch <= 0 {
		batch = 50
	}
	candidates, err := s.repo(ctx).ClaimBreaches(ctx, batch)
	if err != nil {
		return fmt.Errorf("sla: claim breaches: %w", err)
	}
	for _, t := range candidates {
		timer := t
		if terminalCategory(timer.TicketState) {
			continue
		}
		err = db.RunInTenantTx(ctx, s.pool, timer.TenantID, func(ctx context.Context, q db.Querier) error {
			r := repo.NewSLA(q)
			escGroup, escPriority, err := r.PolicyWatch(ctx, timer.PolicyID)
			if err != nil {
				return err
			}
			now := s.clock.Now()
			if err := r.MarkTimerBreached(ctx, timer.ID, now); err != nil {
				if errors.Is(err, repo.ErrSLATimerNotFound) {
					return nil // completed in the meantime — no breach after the fact
				}
				return err
			}
			if err := r.EscalateTicket(ctx, timer.TenantID, timer.TicketID,
				"sla@system", escPriority, escGroup); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, timer.TenantID, timer.TicketID, timer.ID, timer.PolicyName, timer.Kind, "breached",
				jsonRound(map[string]any{"escalate_group": escGroup, "priority": escPriority})); err != nil {
				return err
			}
			payload := s.timerPayload(timer)
			if escGroup != "" {
				members, err := r.GroupMemberIDs(ctx, timer.TenantID, escGroup)
				if err == nil && len(members) > 0 {
					payload = withKey(payload, "escalate_user_ids", members)
				}
			}
			return r.EmitOutbox(ctx, timer.TenantID, timer.TicketID, "sla.breached", payload)
		})
		if err != nil {
			s.deferTimer(ctx, timer.TenantID, timer.ID, err)
		}
	}
	return nil
}

// deferTimer pushes a poison timer out of the claim batch. A lost race
// (ErrSLATimerNotFound) is not a failure. The backoff runs in its own
// transaction because the attempt that failed already rolled back.
func (s *Service) deferTimer(ctx context.Context, tenantID, timerID string, err error) {
	if err == nil || errors.Is(err, repo.ErrSLATimerNotFound) {
		return
	}
	s.logger.Error("sla timer", "timer", timerID, "err", err)
	if derr := db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewSLA(q).DeferTimer(ctx, timerID)
	}); derr != nil {
		s.logger.Error("sla defer timer", "timer", timerID, "err", derr)
	}
}

func (s *Service) timerPayload(t repo.SLATimerRow) []byte {
	due := ""
	if t.DueAt != nil {
		due = t.DueAt.UTC().Format(time.RFC3339)
	}
	return jsonRound(map[string]any{
		"ticket_id":    t.TicketID,
		"number":       t.TicketNumber,
		"title":        t.TicketTitle,
		"kind":         t.Kind,
		"policy":       t.PolicyName,
		"due_at":       due,
		"assignee_id":  deref(t.AssigneeID),
		"requester_id": deref(t.RequesterID),
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func withKey(payload []byte, key string, val any) []byte {
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload
	}
	m[key] = val
	b, err := json.Marshal(m)
	if err != nil {
		return payload
	}
	return b
}

// Recalc rebuilds timers for every open ticket — the `quikticket sla recompute`
// admin command after bulk policy edits. Completed timers are wiped for the
// ticket (a recompute is a statement about current policy), and first_response
// timers that were already satisfied are seeded completed at their historical
// stamp instead of ticking retroactively.
func (s *Service) Recalc(ctx context.Context) (int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return 0, err
	}
	if err := authz.Require(ctx, authz.SLAConfig); err != nil {
		return 0, err
	}
	r := s.repo(ctx)
	ids, err := r.OpenTicketsForRecompute(ctx, a.TenantID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		err := db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
			tkt, err := repo.NewTickets(q).GetTicket(ctx, a.TenantID, id, "")
			if err != nil {
				return err
			}
			if err := s.seedTimers(ctx, tkt); err != nil {
				return err
			}
			n++
			return nil
		})
		if err != nil {
			s.logger.Error("sla recalc", "ticket", id, "err", err)
		}
	}
	return n, nil
}

// seedTimers is OnTicketCreate with recompute niceties: an already-satisfied
// first_response starts completed at its historical stamp.
func (s *Service) seedTimers(ctx context.Context, tkt repo.Ticket) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	policies, err := s.repo(ctx).ListPolicies(ctx, a.TenantID)
	if err != nil {
		return err
	}
	policy, _ := matchPolicy(policies, tkt)
	if policy == nil {
		return nil
	}
	cal, err := s.calendarFor(ctx, a.TenantID, policy)
	if err != nil {
		return err
	}
	r := s.repo(ctx)
	now := s.clock.Now()
	for _, kind := range []string{"first_response", "first_fix", "resolution"} {
		m := targetFor(policy, kind)
		if m == nil {
			continue
		}
		target := mins2ms(*m)
		anchor := tkt.CreatedAt
		state := "running"
		remaining := target
		var duePtr, warnPtr, pausedPtr, completedPtr *time.Time
		if pausesFor(policy, tkt) {
			state = "paused"
			anchor = now
			pausedAt := now
			pausedPtr = &pausedAt
		} else {
			due := cal.Advance(anchor, target)
			warn := cal.Advance(anchor, target*int64(policy.WarnPercent)/100)
			duePtr, warnPtr = &due, &warn
		}
		if kind == "first_response" && tkt.FirstResponseAt != nil {
			state = "completed"
			completedPtr = tkt.FirstResponseAt
			remaining = 0
			duePtr, warnPtr, pausedPtr = nil, nil, nil
		}
		row := repo.SLATimerRow{
			TenantID: a.TenantID, TicketID: tkt.ID, PolicyID: policy.ID, Kind: kind,
			AnchorAt: anchor, TargetMs: target, RemainingMs: remaining,
			State: state, DueAt: duePtr, WarnAt: warnPtr, PausedAt: pausedPtr,
			CompletedAt: completedPtr,
		}
		id, err := r.InsertTimer(ctx, row)
		if err != nil {
			return err
		}
		if id == "" {
			continue // completed or breached history stays
		}
		if err := r.AddEvent(ctx, a.TenantID, tkt.ID, id, policy.Name, kind, "recalculated", nil); err != nil {
			return err
		}
	}
	return nil
}
