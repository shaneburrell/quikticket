package sla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Calendar memoization. Calendars change rarely; policy and calendar writes call
// refreshAll. The cache maps a stable key ("cal:<id>" or "always") to a parsed
// Calendar. Guarded by nothing: worst case is a benign re-parse on a race.
func (s *Service) invalidate(name string) {
	s.calMu.Lock()
	defer s.calMu.Unlock()
	s.cache = map[string]*Calendar{}
}
func (s *Service) refreshAll() { s.invalidate("") }

// calendarFor resolves the calendar a policy row points at.
func (s *Service) calendarFor(ctx context.Context, tenantID string, policy *repo.SLAPolicyRow) (*Calendar, error) {
	if policy.CalendarID == nil || *policy.CalendarID == "" {
		return AlwaysCalendar(), nil
	}
	key := "cal:" + *policy.CalendarID
	s.calMu.Lock()
	if c, ok := s.cache[key]; ok {
		s.calMu.Unlock()
		return c, nil
	}
	s.calMu.Unlock()
	row, err := s.repo(ctx).CalendarByID(ctx, tenantID, *policy.CalendarID)
	if err != nil {
		if errors.Is(err, repo.ErrSLACalendarNotFound) {
			// dangling reference (calendar deleted under a policy): fall back to
			// 24x7 rather than freezing the SLA engine.
			s.logger.Warn("policy calendar missing, using 24x7", "policy", policy.Name)
			return AlwaysCalendar(), nil
		}
		return nil, err
	}
	excs, err := toExcs(row.Exceptions)
	if err != nil {
		return nil, err
	}
	c, err := ParseCalendar(row.Name, row.Timezone, row.Hours, excs)
	if err != nil {
		return nil, err
	}
	s.calMu.Lock()
	s.cache[key] = c
	s.calMu.Unlock()
	return c, nil
}

// calendarByID resolves the calendar via a timer's policy (fresh read, small).
func (s *Service) calendarByID(ctx context.Context, tenantID, policyID string) (*Calendar, error) {
	policies, err := s.repo(ctx).ListPolicies(ctx, tenantID)
	if err != nil {
		return AlwaysCalendar(), nil
	}
	for i := range policies {
		if policies[i].ID == policyID {
			return s.calendarFor(ctx, tenantID, &policies[i])
		}
	}
	return AlwaysCalendar(), nil
}

// matchPolicy returns the first active policy whose conditions hold and that
// defines at least one target. Ordering is the tenant's editorial decision; we
// trust sort.
func matchPolicy(policies []repo.SLAPolicyRow, tkt repo.Ticket) (*repo.SLAPolicyRow, *tickets.Snapshot) {
	snap := routing.Snapshot(tkt)
	for i := range policies {
		p := &policies[i]
		if !p.IsActive {
			continue
		}
		if p.FirstResponseMins == nil && p.FirstFixMins == nil && p.ResolutionMins == nil {
			continue
		}
		conds := tickets.UnmarshalConditions(p.Conditions)
		if why, ok := tickets.CheckConditions(conds, snap); !ok {
			_ = why
			continue
		}
		return p, &snap
	}
	return nil, &snap
}

func targetFor(p *repo.SLAPolicyRow, kind string) *int {
	switch kind {
	case "first_response":
		return p.FirstResponseMins
	case "first_fix":
		return p.FirstFixMins
	case "resolution":
		return p.ResolutionMins
	}
	return nil
}

func mins2ms(m int) int64 { return int64(m) * 60 * 1000 }

// OnTicketCreate starts timers for a brand-new ticket. Runs in the create tx —
// a ticket is never visible without its timers.
func (s *Service) OnTicketCreate(ctx context.Context, tkt repo.Ticket) error {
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
		if terminalCategory(tkt.StatusCategory) {
			at := now
			if _, err := r.InsertTimer(ctx, repo.SLATimerRow{
				TenantID: a.TenantID, TicketID: tkt.ID, PolicyID: policy.ID, Kind: kind,
				AnchorAt: tkt.CreatedAt, TargetMs: target, RemainingMs: 0,
				State: "completed", CompletedAt: &at,
			}); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, "", policy.Name, kind, "completed", nil); err != nil {
				return err
			}
			continue
		}
		due := cal.Advance(tkt.CreatedAt, target)
		warn := cal.Advance(tkt.CreatedAt, target*int64(policy.WarnPercent)/100)
		state, remaining := "running", target
		paused := false
		var pausedAt *time.Time
		if pausesFor(policy, tkt) {
			state, remaining, paused = "paused", target, true
			at := now
			pausedAt = &at
		}
		if _, err := r.InsertTimer(ctx, repo.SLATimerRow{
			TenantID: a.TenantID, TicketID: tkt.ID, PolicyID: policy.ID, Kind: kind,
			AnchorAt: tkt.CreatedAt, TargetMs: target, RemainingMs: remaining,
			State: state, DueAt: &due, WarnAt: &warn, PausedAt: pausedAt,
		}); err != nil {
			return err
		}
		evt := "started"
		if paused {
			evt = "paused"
		}
		if err := r.AddEvent(ctx, a.TenantID, tkt.ID, "", policy.Name, kind, evt, nil); err != nil {
			return err
		}
	}
	return nil
}

// pausesFor decides whether a ticket's current status holds timers: the built-in
// rule is the "pending" status category; policies may add status names.
func pausesFor(p *repo.SLAPolicyRow, tkt repo.Ticket) bool {
	if tkt.StatusCategory == "pending" {
		return true
	}
	for _, name := range p.PauseStatuses {
		if strings.EqualFold(name, tkt.Status) {
			return true
		}
	}
	return false
}

// OnTicketEvent is the engine's main loop: completions, pause/resume, and
// late-matching policies (a ticket promoted to critical gets a fresh SLA from
// that moment — priority-escalation re-anchor).
func (s *Service) OnTicketEvent(ctx context.Context, tkt repo.Ticket, ev tickets.SLAEvent) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	r := s.repo(ctx)
	now := s.clock.Now()
	timers, err := r.ListTicketTimers(ctx, a.TenantID, tkt.ID)
	if err != nil {
		return err
	}
	policies, err := r.ListPolicies(ctx, a.TenantID)
	if err != nil {
		return err
	}
	byID := map[string]*repo.SLAPolicyRow{}
	for i := range policies {
		byID[policies[i].ID] = &policies[i]
	}
	calFor := func(policyID string) (*Calendar, error) {
		if p, ok := byID[policyID]; ok {
			return s.calendarFor(ctx, a.TenantID, p)
		}
		return AlwaysCalendar(), nil
	}

	// 1. resolution ends everything — even late is history now.
	switch tkt.StatusCategory {
	case "resolved", "closed", "canceled":
		for _, t := range timers {
			if t.State != "running" && t.State != "paused" {
				continue
			}
			if err := r.MarkTimerCompleted(ctx, t.ID, now); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, t.ID, t.PolicyName, t.Kind, "completed", jsonRound(map[string]any{"status": tkt.Status})); err != nil {
				return err
			}
		}
		return nil
	}

	isResponse := !ev.AuthorIsRequester && (ev.Kind == "transition" || (ev.Kind == "comment" && ev.Visibility == "public"))

	// 2. a staff response closes first_response; first_fix additionally needs
	// the requester to have spoken since that response — fixing means answering
	// the customer's latest word, not the original one.
	if isResponse {
		// first_fix is gated on first_response's *previous* completion stamp:
		// while first_response is still open, the ticket itself is the customer's
		// latest word, so one staff answer satisfies both phases at once.
		var frPriorDone *time.Time
		for _, t := range timers {
			if t.Kind == "first_response" {
				frPriorDone = t.CompletedAt
			}
			if t.Kind == "first_response" && (t.State == "running" || t.State == "paused") {
				if err := r.MarkTimerCompleted(ctx, t.ID, now); err != nil {
					return err
				}
				if err := r.AddEvent(ctx, a.TenantID, tkt.ID, t.ID, t.PolicyName, t.Kind, "completed", jsonRound(map[string]any{"via": ev.Kind})); err != nil {
					return err
				}
			}
		}
		customerSpoke, err := customerContactAfter(ctx, r, a.TenantID, tkt, frPriorDone)
		if err != nil {
			return err
		}
		if customerSpoke {
			for _, t := range timers {
				if t.Kind == "first_fix" && (t.State == "running" || t.State == "paused") {
					if err := r.MarkTimerCompleted(ctx, t.ID, now); err != nil {
						return err
					}
					if err := r.AddEvent(ctx, a.TenantID, tkt.ID, t.ID, t.PolicyName, t.Kind, "completed", jsonRound(map[string]any{"via": ev.Kind})); err != nil {
						return err
					}
				}
			}
		}
	}

	// 3. Cancel active phases from obsolete policies, plus phases the current
	// policy no longer defines. Keep the cancelled row in the in-memory set so
	// a replacement policy can reactivate the unique ticket/kind row below.
	policy, _ := matchPolicy(policies, tkt)
	cancelledNow := map[string]repo.SLATimerRow{}
	kept := make([]repo.SLATimerRow, 0, len(timers))
	for _, timer := range timers {
		active := timer.State == "running" || timer.State == "paused"
		if active && (policy == nil || timer.PolicyID != policy.ID || targetFor(policy, timer.Kind) == nil) {
			cancelledNow[timer.ID] = timer
			if err := r.CancelTimer(ctx, timer.ID); err != nil {
				return err
			}
			payload := map[string]any{"reason": "policy_no_longer_matches"}
			if policy != nil {
				payload["to_policy"] = policy.Name
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, timer.ID, timer.PolicyName, timer.Kind, "cancelled", jsonRound(payload)); err != nil {
				return err
			}
			timer.State = "cancelled"
		}
		kept = append(kept, timer)
	}
	timers = kept
	if policy == nil {
		return nil
	}

	// 4. pause / resume as the status moves.
	for _, t := range timers {
		if t.State != "running" && t.State != "paused" {
			continue
		}
		pol := byID[t.PolicyID]
		if pol == nil {
			continue
		}
		shouldPause := pausesFor(pol, tkt)
		switch {
		case shouldPause && t.State == "running" && t.DueAt != nil:
			cal, err := calFor(t.PolicyID)
			if err != nil {
				return err
			}
			rem := cal.Between(now, *t.DueAt)
			if rem < 0 {
				rem = 0
			}
			if err := r.MarkTimerPaused(ctx, t.ID, rem, now); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, t.ID, t.PolicyName, t.Kind, "paused", nil); err != nil {
				return err
			}
		case !shouldPause && t.State == "paused":
			cal, err := calFor(t.PolicyID)
			if err != nil {
				return err
			}
			due := cal.Advance(now, t.RemainingMs)
			warn := resumeWarnAt(now, cal, t.TargetMs, t.RemainingMs, pol.WarnPercent, t.WarnedAt, t.WarnAt)
			if err := r.MarkTimerResumed(ctx, t.ID, now, due, warn, t.RemainingMs); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, t.ID, t.PolicyName, t.Kind, "resumed", nil); err != nil {
				return err
			}
		}
	}

	// 5. late policy match or policy switch: a ticket created outside every
	// policy (or updated to match a different policy, e.g. priority P3 -> P1)
	// gets that policy's timers now.
	byKind := map[string]repo.SLATimerRow{}
	for _, t := range timers {
		byKind[t.Kind] = t
	}
	cal, err := s.calendarFor(ctx, a.TenantID, policy)
	if err != nil {
		return err
	}
	shouldPause := pausesFor(policy, tkt)
	for _, kind := range []string{"first_response", "first_fix", "resolution"} {
		m := targetFor(policy, kind)
		if m == nil {
			continue
		}
		target := mins2ms(*m)
		if existing, ok := byKind[kind]; ok {
			reopen := reactivateCompleted(kind, existing.State, ev.Kind, ev.FromCategory, tkt.StatusCategory, tkt.FirstResponseAt)
			if existing.State == "completed" && !reopen {
				continue
			}
			if !reopen && existing.PolicyID == policy.ID && (existing.State == "running" || existing.State == "paused") {
				continue
			}
			// Compute elapsed business time on the prior timer so switching
			// policies preserves time already spent on the ticket.
			var elapsed int64
			if existing.State == "paused" {
				elapsed = existing.TargetMs - existing.RemainingMs
			} else if existing.State == "running" {
				oldCal, err := calFor(existing.PolicyID)
				if err != nil {
					return err
				}
				elapsed = oldCal.Between(existing.AnchorAt, now)
				if existing.TargetMs > existing.RemainingMs {
					elapsed += existing.TargetMs - existing.RemainingMs
				}
			} else if old, ok := cancelledNow[existing.ID]; ok {
				if old.State == "paused" {
					elapsed = old.TargetMs - old.RemainingMs
				} else {
					oldCal, err := calFor(old.PolicyID)
					if err != nil {
						return err
					}
					elapsed = oldCal.Between(old.AnchorAt, now)
					if old.TargetMs > old.RemainingMs {
						elapsed += old.TargetMs - old.RemainingMs
					}
				}
			}
			if elapsed < 0 {
				elapsed = 0
			}
			rem := target - elapsed
			if rem < 0 {
				rem = 0
			}
			state := "running"
			var duePtr, warnPtr, pausedPtr *time.Time
			if shouldPause {
				state = "paused"
				pausedAt := now
				pausedPtr = &pausedAt
			} else {
				due := cal.Advance(now, rem)
				warn := resumeWarnAt(now, cal, target, rem, policy.WarnPercent, nil, nil)
				duePtr, warnPtr = &due, &warn
			}
			if err := r.ReplaceTimer(ctx, existing.ID, repo.SLATimerRow{
				PolicyID: policy.ID, AnchorAt: now, TargetMs: target, RemainingMs: rem,
				State: state, DueAt: duePtr, WarnAt: warnPtr, PausedAt: pausedPtr,
			}); err != nil {
				return err
			}
			if err := r.AddEvent(ctx, a.TenantID, tkt.ID, existing.ID, policy.Name, kind, "recalculated",
				jsonRound(map[string]any{"from_policy": existing.PolicyName, "reanchored": true})); err != nil {
				return err
			}
			continue
		}
		state := "running"
		var duePtr, warnPtr, pausedPtr *time.Time
		if shouldPause {
			state = "paused"
			pausedAt := now
			pausedPtr = &pausedAt
		} else {
			due := cal.Advance(now, target)
			warn := cal.Advance(now, target*int64(policy.WarnPercent)/100)
			duePtr, warnPtr = &due, &warn
		}
		if _, err := r.InsertTimer(ctx, repo.SLATimerRow{
			TenantID: a.TenantID, TicketID: tkt.ID, PolicyID: policy.ID, Kind: kind,
			AnchorAt: now, TargetMs: target, RemainingMs: target, State: state,
			DueAt: duePtr, WarnAt: warnPtr, PausedAt: pausedPtr,
		}); err != nil {
			return err
		}
		if err := r.AddEvent(ctx, a.TenantID, tkt.ID, "", policy.Name, kind, "started", jsonRound(map[string]any{"reanchored": true})); err != nil {
			return err
		}
	}
	return nil
}

// customerContactAfter gates first_fix completion. The ticket itself is the
// customer's opening word, so while first_response is still open (after == nil)
// the answer is trivially yes: the staff response answering the ask answers
// both phases at once. Once first_response already completed, first_fix waits
// for the requester to speak again — a fix means answering their latest word.
func customerContactAfter(ctx context.Context, r *repo.SLARoutes, tenantID string, tkt repo.Ticket, after *time.Time) (bool, error) {
	if after == nil {
		return true, nil
	}
	last, err := r.LastRequesterCommentAt(ctx, tenantID, tkt.ID)
	if err != nil {
		return false, err
	}
	return last != nil && last.After(*after), nil
}

// warnDelayAfterResume is the working time still left, in milliseconds,
// before a resumed timer should fire sla.warned. The warning threshold
// sits at warnPercent of the original target, so the wait is whatever
// budget remains past the tail that is allowed to elapse first:
//
//	remaining - target*(100-warnPercent)/100
//
// A negative result means the threshold is already behind us (half the
// budget left and a 75% warning, for example, used to clamp to 0 and
// fire immediately). Callers clamp that to 0.
func warnDelayAfterResume(targetMs, remainingMs int64, warnPercent int) int64 {
	delay := remainingMs - targetMs*int64(100-warnPercent)/100
	if delay < 0 {
		return 0
	}
	return delay
}

// resumeWarnAt is the warn_at written when a paused timer runs again.
// MarkTimerResumed always stores the timestamp it is given, so an
// already-warned timer is handed its current warn_at and does not
// schedule a second warning. A timer that has not warned yet is
// scheduled warnDelayAfterResume from now.
func resumeWarnAt(now time.Time, cal *Calendar, targetMs, remainingMs int64, warnPercent int, warnedAt, warnAt *time.Time) time.Time {
	if warnedAt != nil {
		if warnAt != nil {
			return *warnAt
		}
		return time.Time{}
	}
	return cal.Advance(now, warnDelayAfterResume(targetMs, remainingMs, warnPercent))
}

func hasTimersForAll(timers []repo.SLATimerRow) bool {
	seen := map[string]bool{}
	for _, t := range timers {
		seen[t.Kind] = true
	}
	return seen["first_response"] && seen["first_fix"] && seen["resolution"]
}

func jsonRound(v map[string]any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// terminalCategory is a workflow category that ends the SLA clock.
func terminalCategory(category string) bool {
	switch category {
	case "resolved", "closed", "canceled":
		return true
	default:
		return false
	}
}

// reactivateCompleted reports whether a completed timer should start a new
// cycle. Resolving completes every running timer; leaving that final status
// must re-seed them. A first response that was actually given stays completed.
func reactivateCompleted(kind, state, eventKind, fromCategory, toCategory string, firstResponseAt *time.Time) bool {
	if state != "completed" || eventKind != "transition" {
		return false
	}
	if !terminalCategory(fromCategory) || terminalCategory(toCategory) {
		return false
	}
	if kind == "first_response" && firstResponseAt != nil {
		return false
	}
	return true
}

// FailureBackoff is how long a failed escalation waits before it may be
// claimed again. attempts is the count before this failure is recorded.
// 2^min(attempts,6) * 30s, matching repo.DeferTimer.
func FailureBackoff(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts > 6 {
		attempts = 6
	}
	return time.Duration(int64(1)<<attempts) * 30 * time.Second
}

// NextFailureAt is the claim time after a failed escalation.
func NextFailureAt(now time.Time, attempts int) time.Time {
	return now.UTC().Add(FailureBackoff(attempts))
}
