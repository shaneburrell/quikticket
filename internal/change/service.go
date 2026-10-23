// Package change implements ITIL change management on top of a generic
// approval engine. The approval engine is entity-typed ('change' today,
// catalog 'request' in Day 8) so approvals, quorums, escalation and veto
// semantics live in exactly one place.
package change

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

var (
	ErrInvalid  = errors.New("change: invalid input")
	ErrNotFound = errors.New("change: not found")
	ErrNoActor  = errors.New("change: no actor in context")
	ErrState    = errors.New("change: illegal transition")
	ErrGuard    = errors.New("change: guard failed")
)

// Service owns change management + the generic approval engine. Every method
// checks authz itself — the one-authorization-path rule (REST and MCP share it).
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	clock  clock.Clock
}

func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger.With("component", "change"), clock: clock.Real{}}
}

// WithClock swaps the service clock (tests); a nil clock restores the real one.
func (s *Service) WithClock(c clock.Clock) *Service {
	s.clock = c
	return s
}

func (s *Service) now() time.Time {
	if s.clock == nil {
		return clock.Real{}.Now()
	}
	return s.clock.Now()
}

func (s *Service) repo(ctx context.Context) *repo.ChangeRoutes {
	return repo.NewChange(db.QuerierFrom(ctx, s.pool))
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, ErrNoActor
	}
	return a, nil
}

// --- state machine -----------------------------------------------------------------

var transitions = map[string][]string{
	"draft":    {"assess", "cancelled"},
	"assess":   {"schedule", "approve", "draft", "cancelled"},
	"schedule": {"approve", "assess", "cancelled"},
	// schedule, assess, and cancelled leave the CAB. Transition voids the open
	// request on those exits; implement keeps an approved request in place.
	"approve":   {"implement", "schedule", "assess", "cancelled"},
	"implement": {"verify", "cancelled"},
	"verify":    {"review", "implement", "cancelled"},
	"review":    {"closed"},
	"closed":    {},
	"cancelled": {},
}

func canTransition(from, to string) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// --- inputs ------------------------------------------------------------------------

// CreateInput is the write shape for a change. CI/model/release references are
// names or ids, resolved here so REST and MCP behave identically.
type CreateInput struct {
	ShortDescription string          `json:"short_description"`
	Description      string          `json:"description,omitempty"`
	Kind             string          `json:"kind,omitempty"` // normal|standard|emergency
	Risk             string          `json:"risk,omitempty"` // low|moderate|high
	Impact           string          `json:"impact,omitempty"`
	CI               string          `json:"ci,omitempty"`
	Model            string          `json:"model,omitempty"`
	Release          string          `json:"release,omitempty"`
	Owner            string          `json:"owner,omitempty"`
	ScheduledStart   *time.Time      `json:"scheduled_start,omitempty"`
	ScheduledEnd     *time.Time      `json:"scheduled_end,omitempty"`
	ImplPlan         string          `json:"implementation_plan,omitempty"`
	BackoutPlan      string          `json:"backout_plan,omitempty"`
	Tasks            json.RawMessage `json:"tasks,omitempty"`
	CIs              []string        `json:"ci_scope,omitempty"` // additional scope CIs
}

// UpdateInput patches editable fields. implement|verify|review|closed|cancelled
// refuse every edit. risk, impact, and the two plans also freeze while a
// pending or approved approval request exists — approvalPlan ran at Submit.
type UpdateInput struct {
	Description    *string         `json:"description,omitempty"`
	Risk           *string         `json:"risk,omitempty"`
	Impact         *string         `json:"impact,omitempty"`
	ImplPlan       *string         `json:"implementation_plan,omitempty"`
	BackoutPlan    *string         `json:"backout_plan,omitempty"`
	Tasks          json.RawMessage `json:"tasks,omitempty"`
	VerifyNotes    *string         `json:"verify_notes,omitempty"`
	ReviewNotes    *string         `json:"review_notes,omitempty"`
	ScheduledStart *time.Time      `json:"scheduled_start,omitempty"`
	ScheduledEnd   *time.Time      `json:"scheduled_end,omitempty"`
	Release        *string         `json:"release,omitempty"`
	CIs            []string        `json:"ci_scope,omitempty"`
}

// TransitionInput drives state moves; fields depend on the target state.
type TransitionInput struct {
	To             string     `json:"to"`
	ScheduledStart *time.Time `json:"scheduled_start,omitempty"`
	ScheduledEnd   *time.Time `json:"scheduled_end,omitempty"`
	Notes          string     `json:"notes,omitempty"`
}

// --- create / read / update / delete --------------------------------------------------

func (s *Service) Create(ctx context.Context, in CreateInput) (repo.Change, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Change{}, err
	}
	if err := authz.Require(ctx, authz.ChangeCreate); err != nil {
		return repo.Change{}, err
	}
	kind := orStr(in.Kind, "normal")
	if !oneOf(kind, []string{"normal", "standard", "emergency"}) {
		return repo.Change{}, fmt.Errorf("change: kind must be normal|standard|emergency: %w", ErrInvalid)
	}
	risk := orStr(in.Risk, "moderate")
	if !oneOf(risk, []string{"low", "moderate", "high"}) {
		return repo.Change{}, fmt.Errorf("change: risk must be low|moderate|high: %w", ErrInvalid)
	}
	impact := orStr(in.Impact, "medium")
	if !oneOf(impact, []string{"critical", "high", "medium", "low"}) {
		return repo.Change{}, fmt.Errorf("change: impact must be critical|high|medium|low: %w", ErrInvalid)
	}
	if strings.TrimSpace(in.ShortDescription) == "" {
		return repo.Change{}, fmt.Errorf("change: short_description is required: %w", ErrInvalid)
	}
	if in.ScheduledStart != nil && in.ScheduledEnd != nil && !in.ScheduledEnd.After(*in.ScheduledStart) {
		return repo.Change{}, fmt.Errorf("change: schedule end must be after start: %w", ErrInvalid)
	}

	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		cmdb := repo.NewCMDB(q)
		ciIDs := []string{}
		var primaryCI string
		if strings.TrimSpace(in.CI) != "" {
			ci, err := cmdb.GetCI(ctx, a.TenantID, in.CI)
			if err != nil {
				return fmt.Errorf("change: unknown ci %q: %w", in.CI, ErrInvalid)
			}
			primaryCI = ci.ID
			ciIDs = append(ciIDs, ci.ID)
		}
		for _, ref := range in.CIs {
			ci, err := cmdb.GetCI(ctx, a.TenantID, ref)
			if err != nil {
				return fmt.Errorf("change: unknown scope ci %q: %w", ref, ErrInvalid)
			}
			ciIDs = append(ciIDs, ci.ID)
		}
		var modelID, tasks, mImpl, mBackout string
		if strings.TrimSpace(in.Model) != "" {
			m, err := r.GetModelByName(ctx, a.TenantID, in.Model)
			if err != nil {
				return fmt.Errorf("change: unknown model %q: %w", in.Model, ErrInvalid)
			}
			if kind == "standard" && riskRank(risk) > riskRank(m.RiskCap) {
				return fmt.Errorf("change: risk %s exceeds the %s cap of standard model %s: %w",
					risk, m.RiskCap, m.Name, ErrInvalid)
			}
			if err := scheduleWithin(in.ScheduledStart, in.ScheduledEnd, m.MaxDurMins); err != nil {
				return err
			}
			modelID = m.ID
			if len(in.Tasks) == 0 {
				tasks = string(m.Tasks)
			}
			mImpl, mBackout = m.ImplPlan, m.BackoutPlan
		}
		var releaseID string
		if strings.TrimSpace(in.Release) != "" {
			rel, err := r.GetReleaseByName(ctx, a.TenantID, in.Release)
			if err != nil {
				return fmt.Errorf("change: unknown release %q: %w", in.Release, ErrInvalid)
			}
			releaseID = rel.ID
		}
		ownerID := strings.TrimSpace(in.Owner)
		if ownerID != "" {
			member, err := r.IsTenantMember(ctx, a.TenantID, ownerID)
			if err != nil {
				return err
			}
			if !member {
				return fmt.Errorf("change: unknown owner %q: %w", ownerID, ErrInvalid)
			}
		}
		tasksRaw := in.Tasks
		if tasks != "" {
			tasksRaw = json.RawMessage(tasks)
		}
		var err error
		id, _, err = r.CreateChange(ctx, a.TenantID, repo.ChangeInput{
			ShortDesc: in.ShortDescription, Description: in.Description, Kind: kind,
			Risk: risk, Impact: impact, CIID: primaryCI, ModelID: modelID, ReleaseID: releaseID,
			OwnerID: ownerID, SchedStart: in.ScheduledStart, SchedEnd: in.ScheduledEnd,
			ImplPlan: firstNonEmpty(in.ImplPlan, mImpl), BackoutPlan: firstNonEmpty(in.BackoutPlan, mBackout),
			Tasks: tasksRaw, CIs: dedupe(ciIDs), CreatedBy: a.UserID,
		})
		if err != nil {
			return err
		}
		return r.AuditChange(ctx, a.TenantID, id, a.UserID, "created",
			json.RawMessage(fmt.Sprintf(`{"kind":%q,"risk":%q,"impact":%q}`, kind, risk, impact)))
	})
	if err != nil {
		return repo.Change{}, notFound(err)
	}
	return s.repo(ctx).GetChange(ctx, a.TenantID, id)
}

func (s *Service) Get(ctx context.Context, ref string) (repo.Change, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Change{}, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return repo.Change{}, err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	return c, notFound(err)
}

func (s *Service) Search(ctx context.Context, f repo.ChangeFilter) ([]repo.Change, int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, 0, err
	}
	if f.CI != "" {
		if ci, err := repo.NewCMDB(db.QuerierFrom(ctx, s.pool)).GetCI(ctx, a.TenantID, f.CI); err == nil {
			f.CI = ci.ID
		}
	}
	return s.repo(ctx).SearchChanges(ctx, a.TenantID, f)
}

func (s *Service) CIs(ctx context.Context, ref string) ([]repo.CI, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ChangeCIs(ctx, a.TenantID, c.ID)
}

func (s *Service) Audit(ctx context.Context, ref string) ([]repo.ChangeAuditRow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ChangeAudit(ctx, a.TenantID, c.ID)
}

func (s *Service) Update(ctx context.Context, ref string, in UpdateInput) (repo.Change, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Change{}, err
	}
	if err := authz.Require(ctx, authz.ChangeCreate); err != nil {
		return repo.Change{}, err
	}
	var out repo.Change
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		// Same row lock as Decide. Without it an edit raced a transition and
		// UpdateChange (matched on id alone) last-write-won onto the new state.
		if err := r.LockChange(ctx, a.TenantID, ref); err != nil {
			return err
		}
		c, err := r.GetChange(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if err := requireChangeActor(ctx, c, a.UserID); err != nil {
			return err
		}
		if oneOf(c.State, []string{"implement", "verify", "review", "closed", "cancelled"}) {
			return fmt.Errorf("change: %s cannot be edited in state %s: %w", c.Number, c.State, ErrState)
		}
		if approvalPaperSet(in) {
			sealed, err := r.HasPendingOrApproved(ctx, a.TenantID, "change", c.ID)
			if err != nil {
				return err
			}
			if sealed {
				return fmt.Errorf("change: %s risk, impact, and plans are frozen while an approval is pending or approved: %w",
					c.Number, ErrState)
			}
		}
		sets := map[string]any{}
		if in.Description != nil {
			sets["description"] = *in.Description
		}
		if in.Risk != nil {
			if !oneOf(*in.Risk, []string{"low", "moderate", "high"}) {
				return fmt.Errorf("change: bad risk: %w", ErrInvalid)
			}
			if c.Kind == "standard" && c.ModelID != "" {
				m, err := r.GetModelByName(ctx, a.TenantID, c.ModelName)
				if err != nil {
					return err
				}
				if riskRank(*in.Risk) > riskRank(m.RiskCap) {
					return fmt.Errorf("change: risk %s exceeds the %s cap of standard model %s: %w",
						*in.Risk, m.RiskCap, m.Name, ErrInvalid)
				}
			}
			sets["risk"] = *in.Risk
		}
		if in.Impact != nil {
			if !oneOf(*in.Impact, []string{"critical", "high", "medium", "low"}) {
				return fmt.Errorf("change: bad impact: %w", ErrInvalid)
			}
			sets["impact"] = *in.Impact
		}
		if in.ImplPlan != nil {
			sets["implementation_plan"] = *in.ImplPlan
		}
		if in.BackoutPlan != nil {
			sets["backout_plan"] = *in.BackoutPlan
		}
		if len(in.Tasks) > 0 {
			if !json.Valid(in.Tasks) {
				return fmt.Errorf("change: tasks must be valid JSON: %w", ErrInvalid)
			}
			sets["tasks"] = in.Tasks
		}
		if in.VerifyNotes != nil {
			sets["verify_notes"] = *in.VerifyNotes
		}
		if in.ReviewNotes != nil {
			sets["review_notes"] = *in.ReviewNotes
		}
		if in.ScheduledStart != nil || in.ScheduledEnd != nil {
			start, end := c.SchedStart, c.SchedEnd
			if in.ScheduledStart != nil {
				start = in.ScheduledStart
			}
			if in.ScheduledEnd != nil {
				end = in.ScheduledEnd
			}
			if start != nil && end != nil && !end.After(*start) {
				return fmt.Errorf("change: schedule end must be after start: %w", ErrInvalid)
			}
			if err := s.enforceModelDuration(ctx, r, a.TenantID, c, start, end); err != nil {
				return err
			}
			if oneOf(c.State, []string{"schedule", "approve"}) {
				rep, err := s.checkFreeze(ctx, r, a.TenantID, c, start, end)
				if err != nil {
					return err
				}
				sets["conflict_report"] = mustJSON(rep)
			}
			sealed, err := r.HasPendingOrApproved(ctx, a.TenantID, "change", c.ID)
			if err != nil {
				return err
			}
			if sealed {
				if err := r.VoidApprovalsFor(ctx, a.TenantID, "change", c.ID); err != nil {
					return err
				}
				if c.State == "approve" {
					sets["state"] = "schedule"
				}
				if err := r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, "approval:reopened",
					mustJSON(map[string]any{"why": "schedule changed after approval"})); err != nil {
					return err
				}
			}
			sets["scheduled_start"] = start
			sets["scheduled_end"] = end
		}
		if in.Release != nil {
			relID := ""
			if strings.TrimSpace(*in.Release) != "" {
				rel, err := r.GetReleaseByName(ctx, a.TenantID, *in.Release)
				if err != nil {
					return fmt.Errorf("change: unknown release %q: %w", *in.Release, ErrInvalid)
				}
				relID = rel.ID
			}
			sets["release_id"] = nilIfEmpty(relID)
		}
		out, err = r.UpdateChange(ctx, a.TenantID, c.ID, c.State, sets)
		if err != nil {
			return err
		}
		if len(in.CIs) > 0 {
			cmdb := repo.NewCMDB(q)
			ids := []string{}
			for _, x := range in.CIs {
				ci, err := cmdb.GetCI(ctx, a.TenantID, x)
				if err != nil {
					return fmt.Errorf("change: unknown scope ci %q: %w", x, ErrInvalid)
				}
				ids = append(ids, ci.ID)
			}
			if err := r.SetChangeCIs(ctx, a.TenantID, c.ID, ids); err != nil {
				return err
			}
		}
		return r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, "updated", json.RawMessage(`{}`))
	})
	if err != nil {
		return repo.Change{}, notFound(err)
	}
	return out, nil
}

func (s *Service) Delete(ctx context.Context, ref string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.ChangeCreate); err != nil {
		return err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	if err != nil {
		return notFound(err)
	}
	if err := requireChangeActor(ctx, c, a.UserID); err != nil {
		return err
	}
	if c.State != "draft" {
		return fmt.Errorf("change: only drafts can be deleted (state %s): %w", c.State, ErrState)
	}
	return notFound(s.repo(ctx).DeleteChange(ctx, a.TenantID, c.ID))
}

// --- transitions -----------------------------------------------------------------------

func (s *Service) Transition(ctx context.Context, ref string, in TransitionInput) (repo.Change, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Change{}, err
	}
	if err := authz.Require(ctx, authz.ChangeCreate); err != nil {
		return repo.Change{}, err
	}
	var out repo.Change
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		// Pin the row before reading state. implement and cancel used to race
		// a second writer; the prior-state predicate on UpdateChange then turns
		// the loser's stale write into a conflict instead of an overwrite.
		if err := r.LockChange(ctx, a.TenantID, ref); err != nil {
			return err
		}
		c, err := r.GetChange(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		to := in.To
		if to == "submit" { // sugar: submit == the approval submission below
			return fmt.Errorf("change: use submit for approval submission: %w", ErrState)
		}
		if !canTransition(c.State, to) {
			return fmt.Errorf("change: %s cannot move %s → %s: %w", c.Number, c.State, to, ErrState)
		}
		// Leaving approve except toward implement abandons the open CAB
		// request. A rejection must not yank a rescheduled change back to
		// assess, and a later submit must be able to open a fresh request.
		if c.State == "approve" && to != "implement" {
			if err := r.CancelApprovalsFor(ctx, a.TenantID, "change", c.ID); err != nil {
				return err
			}
		}
		sets := map[string]any{"state": to}
		switch to {
		case "schedule":
			start, end := c.SchedStart, c.SchedEnd
			if in.ScheduledStart != nil {
				start = in.ScheduledStart
			}
			if in.ScheduledEnd != nil {
				end = in.ScheduledEnd
			}
			if start == nil || end == nil {
				return fmt.Errorf("change: scheduling needs scheduled_start and scheduled_end: %w", ErrGuard)
			}
			if !end.After(*start) {
				return fmt.Errorf("change: schedule end must be after start: %w", ErrInvalid)
			}
			if err := s.enforceModelDuration(ctx, r, a.TenantID, c, start, end); err != nil {
				return err
			}
			sets["scheduled_start"], sets["scheduled_end"] = start, end
			rep, err := s.checkFreeze(ctx, r, a.TenantID, c, start, end)
			if err != nil {
				return err
			}
			sets["conflict_report"] = mustJSON(rep)
		case "approve":
			return fmt.Errorf("change: entering approve goes through submit_for_approval: %w", ErrState)
		case "implement":
			if err := authz.Require(ctx, authz.ChangeImplement); err != nil {
				return err
			}
			ok, err := implementationAllowed(ctx, r, a.TenantID, c)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("change: %s is not approved yet (submit for approval first): %w", c.Number, ErrGuard)
			}
			if c.SchedStart == nil || c.SchedEnd == nil {
				return fmt.Errorf("change: %s needs a schedule window before implementation: %w", c.Number, ErrGuard)
			}
			// A blocking freeze declared after scheduling still stops the rollout.
			if _, err := s.checkFreeze(ctx, r, a.TenantID, c, c.SchedStart, c.SchedEnd); err != nil {
				return err
			}
			now := s.now()
			if now.Before(*c.SchedStart) || !now.Before(*c.SchedEnd) {
				return fmt.Errorf("change: %s is outside its schedule window: %w", c.Number, ErrGuard)
			}
			if err := s.enforceModelDuration(ctx, r, a.TenantID, c, c.SchedStart, c.SchedEnd); err != nil {
				return err
			}
			sets["implemented_at"] = repo.Raw("clock_timestamp()")
		case "review":
			if strings.TrimSpace(c.VerifyNotes) == "" && in.Notes != "" {
				sets["verify_notes"] = in.Notes
			}
		case "closed":
			notes := c.ReviewNotes
			if in.Notes != "" {
				notes = in.Notes
			}
			if strings.TrimSpace(notes) == "" {
				return fmt.Errorf("change: closing needs a post-implementation review (notes): %w", ErrGuard)
			}
			sets["review_notes"] = notes
			sets["closed_at"] = repo.Raw("clock_timestamp()")
			sets["close_reason"] = orStr(in.Notes, "completed")
		case "cancelled":
			if err := r.CancelApprovalsFor(ctx, a.TenantID, "change", c.ID); err != nil {
				return err
			}
		}
		upd, err := r.UpdateChange(ctx, a.TenantID, c.ID, c.State, sets)
		if err != nil {
			return err
		}
		if err := r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, "transition:"+to,
			mustJSON(map[string]any{"from": c.State, "notes": in.Notes})); err != nil {
			return err
		}
		if err := emitChange(ctx, q, a.TenantID, upd, "change.transitioned",
			fmt.Sprintf("moved to %s", to), nil); err != nil {
			return err
		}
		out = upd
		return nil
	})
	if err != nil {
		return repo.Change{}, notFound(err)
	}
	return out, nil
}

// implementationAllowed: both plans are non-empty, and either the latest
// request is approved or a standard change's model pre-approved it (emergency
// must still pass one manager approval — that is the fast path, not the no
// path). An empty or whitespace plan never passes, even when the latest
// request is already approved — approvalPlan ran only at Submit, and a later
// edit must not smuggle a blank plan into implement.
func implementationAllowed(ctx context.Context, r *repo.ChangeRoutes, tenantID string, c repo.Change) (bool, error) {
	if strings.TrimSpace(c.ImplPlan) == "" || strings.TrimSpace(c.BackoutPlan) == "" {
		return false, fmt.Errorf("change: %s needs an implementation and backout plan before implement: %w",
			c.Number, ErrGuard)
	}
	if c.Kind == "standard" {
		req, err := r.ApprovalForLatest(ctx, tenantID, "change", c.ID)
		if errors.Is(err, repo.ErrApprovalNotFound) {
			return true, nil // pre-approved standard template
		}
		if err != nil {
			return false, err
		}
		return req.State == "approved", nil
	}
	req, err := r.ApprovalForLatest(ctx, tenantID, "change", c.ID)
	if err != nil {
		if errors.Is(err, repo.ErrApprovalNotFound) {
			return false, nil
		}
		return false, err
	}
	return req.State == "approved", nil
}

// --- submission + approvals ---------------------------------------------------------------

// approvalPlan is the risk × impact matrix, kept in one reviewable place:
//
//	impact critical OR risk high  → 2 sequential steps: service owner, then manager
//	                                  (manager step escalates to admin)
//	risk moderate + impact high   → 1 step: role manager
//	everything else               → 1 step: role agent (peer review)
//	emergency                     → 1 step: role manager, due in 2h (fast path)
//	standard (model, no approval) → no request at all
//
// due: normal steps 48h, emergency 2h, low-risk peer review 72h.
func approvalPlan(kind, risk, impact string, dueMins int) []repo.StepInput {
	if kind == "emergency" {
		return []repo.StepInput{{
			Label: "Emergency CAB (manager)", ApproverKind: "role", ApproverRef: "manager",
			Quorum: 1, DueMins: 120, EscalateRole: "admin",
		}}
	}
	if impact == "critical" || risk == "high" {
		return []repo.StepInput{
			{Label: "Service owner", ApproverKind: "role", ApproverRef: "manager",
				Quorum: 1, DueMins: dueMins, EscalateRole: "admin"},
			{Label: "Change manager", ApproverKind: "role", ApproverRef: "manager",
				Quorum: 1, DueMins: dueMins, EscalateRole: "admin"},
		}
	}
	if risk == "moderate" && impact == "high" {
		return []repo.StepInput{{
			Label: "Change manager", ApproverKind: "role", ApproverRef: "manager",
			Quorum: 1, DueMins: dueMins, EscalateRole: "admin",
		}}
	}
	return []repo.StepInput{{
		Label: "Peer review", ApproverKind: "role", ApproverRef: "agent",
		Quorum: 1, DueMins: 72 * 60, EscalateRole: "manager",
	}}
}

// ownerStep upgrades the generic plan when the primary CI has a named owner:
// the acceptance line "2 approvals including the service owner" lands.
// A database error is returned; an absent owner leaves the plan unchanged.
func ownerStepFor(ctx context.Context, r *repo.ChangeRoutes, tenantID string, c repo.Change, base []repo.StepInput) ([]repo.StepInput, error) {
	if c.CIID == "" || len(base) < 2 || base[0].Label != "Service owner" {
		return base, nil
	}
	owner, err := r.CIServiceOwner(ctx, tenantID, c.CIID)
	if err != nil {
		return nil, fmt.Errorf("change: service owner: %w", err)
	}
	if owner == "" {
		return base, nil
	}
	out := append([]repo.StepInput{}, base...)
	out[0] = repo.StepInput{Label: "Service owner", ApproverKind: "user", ApproverRef: owner,
		Quorum: 1, DueMins: base[0].DueMins, EscalateRole: "admin"}
	return out, nil
}

// Submit moves assess → approve and builds the approval request (or waves it
// through: pre-approved standard changes). Auto-approves steps whose only
// candidate is the requester — the classic self-approval guard.
func (s *Service) Submit(ctx context.Context, ref string) (repo.Change, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Change{}, err
	}
	if err := authz.Require(ctx, authz.ChangeCreate); err != nil {
		return repo.Change{}, err
	}
	var out repo.Change
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		// Two submits both used to observe "no pending request" and insert
		// one each. The row lock serializes them; the partial unique index
		// is the backstop if a second insert still races in.
		if err := r.LockChange(ctx, a.TenantID, ref); err != nil {
			return err
		}
		c, err := r.GetChange(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if err := requireChangeActor(ctx, c, a.UserID); err != nil {
			return err
		}
		if c.State == "draft" {
			if _, err := r.UpdateChange(ctx, a.TenantID, c.ID, c.State, map[string]any{"state": "assess"}); err != nil {
				return err
			}
			c.State = "assess"
		}
		if c.State != "assess" && c.State != "schedule" {
			return fmt.Errorf("change: %s submits from assess or schedule (state %s): %w", c.Number, c.State, ErrState)
		}
		if _, err := r.ActiveApprovalFor(ctx, a.TenantID, "change", c.ID); err == nil {
			return fmt.Errorf("change: %s already has an open approval: %w", c.Number, ErrState)
		}
		if strings.TrimSpace(c.ImplPlan) == "" || strings.TrimSpace(c.BackoutPlan) == "" {
			return fmt.Errorf("change: %s needs an implementation and backout plan before submitting: %w",
				c.Number, ErrGuard)
		}
		if c.SchedStart != nil && c.SchedEnd != nil {
			if _, err := s.checkFreeze(ctx, r, a.TenantID, c, c.SchedStart, c.SchedEnd); err != nil {
				return err
			}
		}
		now := s.now()
		sets := map[string]any{"state": "approve", "submitted_at": now}

		if c.Kind == "standard" {
			needs := true
			if c.ModelID != "" {
				m, err := r.GetModelByName(ctx, a.TenantID, c.ModelName)
				if err == nil {
					needs = m.NeedsAppr
				}
			}
			if !needs {
				sets["submitted_at"] = now
				upd, err := r.UpdateChange(ctx, a.TenantID, c.ID, c.State, sets)
				if err != nil {
					return err
				}
				if err := r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, "submitted",
					json.RawMessage(`{"auto_approved": true, "via": "standard model"}`)); err != nil {
					return err
				}
				if err := emitChange(ctx, q, a.TenantID, upd, "change.approved",
					"pre-approved standard change, ready to implement", nil); err != nil {
					return err
				}
				out = upd
				return nil
			}
		}

		dueMins := 48 * 60
		if c.Kind == "emergency" {
			dueMins = 120
		}
		plan, err := ownerStepFor(ctx, r, a.TenantID, c, approvalPlan(c.Kind, c.Risk, c.Impact, dueMins))
		if err != nil {
			return err
		}
		reqID, err := r.CreateApprovalRequest(ctx, a.TenantID, "change", c.ID,
			c.Number+": "+c.ShortDesc, "sequential", a.UserID, plan)
		if db.IsUnique(err) {
			return fmt.Errorf("change: %s already has an open approval: %w", c.Number, ErrState)
		}
		if err != nil {
			return err
		}
		// self-approval guard: a step whose only candidate is the requester is
		// skipped (loop, because step 1 skipping can expose step 2 to the same rule).
		for {
			req, err := r.ActiveApprovalFor(ctx, a.TenantID, "change", c.ID)
			if err != nil || req.State != "pending" {
				break
			}
			skipped := false
			for _, st := range req.Steps {
				if st.State != "active" {
					continue
				}
				cands, err := candidatesFor(ctx, r, a.TenantID, st)
				if err != nil {
					return err
				}
				if len(cands) == 1 && cands[0] == a.UserID {
					if err := r.SkipStep(ctx, st.ID, "requester is the only candidate"); err != nil {
						return err
					}
					if _, err := r.ResolveStepAfterDecision(ctx, a.TenantID, reqID); err != nil {
						return err
					}
					skipped = true
				}
				break
			}
			if !skipped {
				break
			}
		}
		req, err := r.ApprovalForLatest(ctx, a.TenantID, "change", c.ID)
		if err != nil {
			return err
		}
		upd, err := r.UpdateChange(ctx, a.TenantID, c.ID, c.State, sets)
		if err != nil {
			return err
		}
		if err := r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, "submitted",
			mustJSON(map[string]any{"approval_id": reqID, "steps": len(plan), "outcome": req.State})); err != nil {
			return err
		}
		switch req.State {
		case "approved":
			if err := emitChange(ctx, q, a.TenantID, upd, "change.approved",
				"approved without further approvals", nil); err != nil {
				return err
			}
		case "pending":
			recipients := pendingRecipients(ctx, r, a.TenantID, req)
			if err := emitChange(ctx, q, a.TenantID, upd, "change.submitted",
				"awaiting your approval", recipients); err != nil {
				return err
			}
		}
		out = upd
		return nil
	})
	if err != nil {
		return repo.Change{}, notFound(err)
	}
	return out, nil
}

func candidatesFor(ctx context.Context, r *repo.ChangeRoutes, tenantID string, st repo.ApprovalStep) ([]string, error) {
	if st.ApproverKind == "user" {
		return []string{st.ApproverRef}, nil
	}
	return r.RoleMembers(ctx, tenantID, st.ApproverRef)
}

func pendingRecipients(ctx context.Context, r *repo.ChangeRoutes, tenantID string, req repo.ApprovalRequest) []string {
	seen := map[string]bool{}
	var out []string
	for _, st := range req.Steps {
		if st.State != "active" {
			continue
		}
		cands, err := candidatesFor(ctx, r, tenantID, st)
		if err != nil {
			continue
		}
		for _, c := range cands {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// Decide records the actor's approval/rejection of the change's active step.
// change:read is required here, not only on the HTTP route: MCP calls this
// method directly and must not skip the check.
func (s *Service) Decide(ctx context.Context, ref string, approve bool, comment string) (repo.ApprovalRequest, string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.ApprovalRequest{}, "", err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return repo.ApprovalRequest{}, "", err
	}
	decision := "rejected"
	if approve {
		decision = "approved"
	}
	var req repo.ApprovalRequest
	var outcome string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		// Serialize concurrent decisions before anything reads approval
		// state; the racing loser then faces the same "no active approval"
		// guard a late sequential decider already gets.
		if err := r.LockChange(ctx, a.TenantID, ref); err != nil {
			return err
		}
		c, err := r.GetChange(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		// A decision applies only while the change is still in approve.
		// Reschedule and cancel void the open request; a late rejection must
		// not pull that change back to assess.
		if c.State != "approve" {
			return fmt.Errorf("change: %s is in %s; approval decisions require approve: %w", c.Number, c.State, ErrState)
		}
		req, err = r.ActiveApprovalFor(ctx, a.TenantID, "change", c.ID)
		if errors.Is(err, repo.ErrApprovalNotFound) {
			return fmt.Errorf("change: %s has no active approval request (already decided?): %w", c.Number, ErrState)
		}
		if err != nil {
			return err
		}
		var step repo.ApprovalStep
		for _, st := range req.Steps {
			if st.State == "active" {
				step = st
				break
			}
		}
		stepID, stepLabel := step.ID, step.Label
		if stepID == "" {
			return fmt.Errorf("change: no active approval step: %w", ErrState)
		}
		ok, err := r.IsCandidate(ctx, a.TenantID, stepID, a.UserID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("change: only %q may decide this step: %w", stepLabel, repo.ErrNotCandidate)
		}
		// Self-approval guard, decide side: the requester may approve only a step
		// on which they are the sole candidate (admins may override).
		if approve && req.RequestedBy == a.UserID && !authz.Can(ctx, authz.AdminAll) {
			cands, err := candidatesFor(ctx, r, a.TenantID, step)
			if err != nil {
				return err
			}
			for _, cand := range cands {
				if cand != a.UserID {
					return fmt.Errorf("change: the requester cannot approve their own change while other approvers are eligible for %q: %w",
						stepLabel, repo.ErrNotCandidate)
				}
			}
		}
		if err := r.RecordDecision(ctx, a.TenantID, stepID, a.UserID, decision, comment); err != nil {
			return err
		}
		outcome, err = r.ResolveStepAfterDecision(ctx, a.TenantID, req.ID)
		if err != nil {
			return err
		}
		if err := r.AuditChange(ctx, a.TenantID, c.ID, a.UserID, decision,
			mustJSON(map[string]any{"step": stepLabel, "comment": comment, "request_state": outcome})); err != nil {
			return err
		}
		req, err = r.ApprovalForLatest(ctx, a.TenantID, "change", c.ID)
		if err != nil {
			return err
		}
		switch outcome {
		case "approved":
			if err := emitChange(ctx, q, a.TenantID, c, "change.approved",
				"approved — ready to implement", nil); err != nil {
				return err
			}
		case "rejected":
			if _, err := r.UpdateChange(ctx, a.TenantID, c.ID, c.State, map[string]any{"state": "assess"}); err != nil {
				return err
			}
			if err := r.AuditChange(ctx, a.TenantID, c.ID, "", "transition:assess",
				json.RawMessage(`{"why":"approval rejected"}`)); err != nil {
				return err
			}
			detail := "rejected"
			if comment != "" {
				detail += ": " + comment
			}
			if err := emitChange(ctx, q, a.TenantID, c, "change.rejected", detail, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return repo.ApprovalRequest{}, "", notFound(err)
	}
	return req, outcome, nil
}

// Approvals shows the change's latest approval request (steps included).
func (s *Service) Approvals(ctx context.Context, ref string) (repo.ApprovalRequest, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.ApprovalRequest{}, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return repo.ApprovalRequest{}, err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	if err != nil {
		return repo.ApprovalRequest{}, notFound(err)
	}
	req, err := s.repo(ctx).ApprovalForLatest(ctx, a.TenantID, "change", c.ID)
	return req, notFound(err)
}

// MyApprovals lists the caller's open approval steps.
type MyApproval struct {
	StepID    string     `json:"step_id"`
	RequestID string     `json:"request_id"`
	Subject   string     `json:"subject"`
	Label     string     `json:"label"`
	DueAt     *time.Time `json:"due_at,omitempty"`
	Escalated bool       `json:"escalated"`
}

func (s *Service) MyApprovals(ctx context.Context) ([]MyApproval, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	steps, err := s.repo(ctx).PendingStepsForUser(ctx, a.TenantID, a.UserID)
	if err != nil {
		return nil, err
	}
	out := []MyApproval{}
	for _, st := range steps {
		out = append(out, MyApproval{
			StepID: st.ID, RequestID: st.RequestID, Subject: st.Subject, Label: st.Label,
			DueAt: st.DueAt, Escalated: st.EscalatedAt != nil,
		})
	}
	return out, nil
}

// --- conflicts -------------------------------------------------------------------------

func (s *Service) Conflicts(ctx context.Context, ref string) (repo.ChangeConflict, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.ChangeConflict{}, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return repo.ChangeConflict{}, err
	}
	c, err := s.repo(ctx).GetChange(ctx, a.TenantID, ref)
	if err != nil {
		return repo.ChangeConflict{}, notFound(err)
	}
	if c.SchedStart == nil || c.SchedEnd == nil {
		return repo.ChangeConflict{}, fmt.Errorf("change: %s has no schedule window to check: %w", c.Number, ErrInvalid)
	}
	rep, err := s.scanConflicts(ctx, s.repo(ctx), a.TenantID, c, c.SchedStart, c.SchedEnd)
	if err != nil {
		return repo.ChangeConflict{}, err
	}
	if _, err := s.repo(ctx).UpdateChange(ctx, a.TenantID, c.ID, c.State, map[string]any{"conflict_report": mustJSON(rep)}); err != nil {
		return repo.ChangeConflict{}, notFound(err)
	}
	return rep, nil
}

// checkFreeze scans the window for conflicts and refuses a non-emergency change
// that overlaps a blocking freeze. It fails closed when freezes cannot be read.
func (s *Service) checkFreeze(ctx context.Context, r *repo.ChangeRoutes, tenantID string,
	c repo.Change, start, end *time.Time) (repo.ChangeConflict, error) {
	rep, err := s.scanConflicts(ctx, r, tenantID, c, start, end)
	if err != nil {
		return rep, err
	}
	if c.Kind == "emergency" || start == nil || end == nil {
		return rep, nil
	}
	if rep.Freezes == nil {
		ids, err := scopeCIs(ctx, r, tenantID, c)
		if err != nil {
			return rep, err
		}
		freezes, err := r.OverlappingFreezeWindows(ctx, tenantID, ids, *start, *end)
		if err != nil {
			return rep, fmt.Errorf("change: freeze check: %w", err)
		}
		rep.Freezes = freezes
	}
	for _, fw := range rep.Freezes {
		if fw.Enforcement == "block" {
			return rep, fmt.Errorf("change: %s overlaps blocking change freeze %q (%s): %w",
				c.Number, fw.Name, fw.Reason, ErrGuard)
		}
	}
	return rep, nil
}

func scopeCIs(ctx context.Context, r *repo.ChangeRoutes, tenantID string, c repo.Change) ([]string, error) {
	ids := []string{}
	if c.CIID != "" {
		ids = append(ids, c.CIID)
	}
	extra, err := r.ChangeCIs(ctx, tenantID, c.ID)
	if err != nil {
		return nil, fmt.Errorf("change: scope cis: %w", err)
	}
	for _, x := range extra {
		ids = append(ids, x.ID)
	}
	return dedupe(ids), nil
}

func (s *Service) scanConflicts(ctx context.Context, r *repo.ChangeRoutes, tenantID string,
	c repo.Change, start, end *time.Time) (repo.ChangeConflict, error) {
	ids, err := scopeCIs(ctx, r, tenantID, c)
	if err != nil {
		return repo.ChangeConflict{}, err
	}
	var rep repo.ChangeConflict
	if len(ids) > 0 && start != nil && end != nil {
		found, err := r.FindConflicts(ctx, tenantID, c.ID, ids, *start, *end)
		if err != nil {
			return rep, fmt.Errorf("change: conflict scan: %w", err)
		}
		rep = found
	}
	if start != nil && end != nil {
		freezes, err := r.OverlappingFreezeWindows(ctx, tenantID, ids, *start, *end)
		if err != nil {
			return rep, fmt.Errorf("change: freeze scan: %w", err)
		}
		rep.Freezes = freezes
	}
	return rep, nil
}

func (s *Service) enforceModelDuration(ctx context.Context, r *repo.ChangeRoutes, tenantID string, c repo.Change, start, end *time.Time) error {
	if c.ModelID == "" || c.ModelName == "" || start == nil || end == nil {
		return nil
	}
	m, err := r.GetModelByName(ctx, tenantID, c.ModelName)
	if err != nil {
		return fmt.Errorf("change: model duration: %w", err)
	}
	return scheduleWithin(start, end, m.MaxDurMins)
}

func scheduleWithin(start, end *time.Time, maxMins int) error {
	if maxMins <= 0 || start == nil || end == nil {
		return nil
	}
	if end.Sub(*start) > time.Duration(maxMins)*time.Minute {
		return fmt.Errorf("change: schedule exceeds the model maximum of %d minutes: %w", maxMins, ErrGuard)
	}
	return nil
}

func requireChangeActor(ctx context.Context, c repo.Change, actorID string) error {
	if authz.Can(ctx, authz.AdminAll) {
		return nil
	}
	if c.CreatedBy != "" && c.CreatedBy == actorID {
		return nil
	}
	if c.OwnerID != nil && *c.OwnerID == actorID {
		return nil
	}
	return fmt.Errorf("change: only the owner may modify %s: %w", c.Number, authz.ErrDenied{})
}

// --- models + releases ---------------------------------------------------------------------

type ModelInput struct {
	Description string          `json:"description,omitempty"`
	RiskCap     string          `json:"risk_cap,omitempty"`
	MaxDurMins  int             `json:"max_duration_mins,omitempty"`
	ImplPlan    string          `json:"implementation_plan,omitempty"`
	BackoutPlan string          `json:"backout_plan,omitempty"`
	Tasks       json.RawMessage `json:"tasks,omitempty"`
	NeedsAppr   *bool           `json:"requires_approval,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
}

func (s *Service) ListModels(ctx context.Context) ([]repo.ChangeModel, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListModels(ctx, a.TenantID)
}

func (s *Service) UpsertModel(ctx context.Context, name string, in ModelInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return "", err
	}
	cap := orStr(in.RiskCap, "low")
	if !oneOf(cap, []string{"low", "moderate"}) {
		return "", fmt.Errorf("change: model risk cap must be low|moderate: %w", ErrInvalid)
	}
	needs := false
	if in.NeedsAppr != nil {
		needs = *in.NeedsAppr
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	dur := in.MaxDurMins
	if dur <= 0 {
		dur = 120
	}
	return s.repo(ctx).UpsertModel(ctx, a.TenantID, repo.ChangeModel{
		Name: name, Description: in.Description, RiskCap: cap, MaxDurMins: dur,
		ImplPlan: in.ImplPlan, BackoutPlan: in.BackoutPlan, Tasks: in.Tasks,
		NeedsAppr: needs, IsActive: active,
	})
}

func (s *Service) DeleteModel(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return err
	}
	return notFound(s.repo(ctx).DeleteModel(ctx, a.TenantID, id))
}

type ReleaseInput struct {
	Description string `json:"description,omitempty"`
	PlannedOn   string `json:"planned_on,omitempty"` // YYYY-MM-DD
	State       string `json:"state,omitempty"`
}

func (s *Service) ListReleases(ctx context.Context) ([]repo.Release, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListReleases(ctx, a.TenantID)
}

func (s *Service) UpsertRelease(ctx context.Context, name string, in ReleaseInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return "", err
	}
	state := orStr(in.State, "planned")
	if !oneOf(state, []string{"planned", "pending", "completed", "backlisted"}) {
		return "", fmt.Errorf("change: release state invalid: %w", ErrInvalid)
	}
	var planned *time.Time
	if strings.TrimSpace(in.PlannedOn) != "" {
		t, err := time.Parse("2006-01-02", in.PlannedOn)
		if err != nil {
			return "", fmt.Errorf("change: planned_on must be YYYY-MM-DD: %w", ErrInvalid)
		}
		planned = &t
	}
	return s.repo(ctx).UpsertRelease(ctx, a.TenantID, repo.Release{
		Name: name, Description: in.Description, PlannedOn: planned, State: state,
	})
}

func (s *Service) DeleteRelease(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return err
	}
	return notFound(s.repo(ctx).DeleteRelease(ctx, a.TenantID, id))
}

// --- change freeze windows ---------------------------------------------------------------

// FreezeInput is the admin write shape for a global or service-scoped change blackout window.
type FreezeInput struct {
	Name         string    `json:"name"`
	Reason       string    `json:"reason,omitempty"`
	StartsAt     time.Time `json:"starts_at"`
	EndsAt       time.Time `json:"ends_at"`
	ScopeService string    `json:"scope_service,omitempty"` // optional business_service id or name
	Enforcement  string    `json:"enforcement,omitempty"`   // warn|block
}

// ListFreezes returns the tenant's change freeze windows.
func (s *Service) ListFreezes(ctx context.Context) ([]repo.ChangeFreezeWindow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ChangeRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListFreezeWindows(ctx, a.TenantID)
}

// UpsertFreeze creates or updates a change freeze window by name.
func (s *Service) UpsertFreeze(ctx context.Context, in FreezeInput) (repo.ChangeFreezeWindow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.ChangeFreezeWindow{}, err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return repo.ChangeFreezeWindow{}, err
	}
	name := strings.TrimSpace(in.Name)
	if len(name) < 2 {
		return repo.ChangeFreezeWindow{}, fmt.Errorf("change: freeze name must be at least 2 characters: %w", ErrInvalid)
	}
	if in.StartsAt.IsZero() || in.EndsAt.IsZero() || !in.EndsAt.After(in.StartsAt) {
		return repo.ChangeFreezeWindow{}, fmt.Errorf("change: freeze ends_at must be after starts_at: %w", ErrInvalid)
	}
	enf := strings.ToLower(strings.TrimSpace(orStr(in.Enforcement, "block")))
	if !oneOf(enf, []string{"warn", "block"}) {
		return repo.ChangeFreezeWindow{}, fmt.Errorf("change: freeze enforcement must be warn|block: %w", ErrInvalid)
	}
	var out repo.ChangeFreezeWindow
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewChange(q)
		scopeID := ""
		if strings.TrimSpace(in.ScopeService) != "" {
			sid, serr := r.ResolveServiceRef(ctx, a.TenantID, strings.TrimSpace(in.ScopeService))
			if serr != nil {
				return fmt.Errorf("change: unknown scope service %q: %w", in.ScopeService, ErrInvalid)
			}
			scopeID = sid
		}
		var uerr error
		out, uerr = r.UpsertFreezeWindow(ctx, a.TenantID, repo.ChangeFreezeWindow{
			Name:           name,
			Reason:         strings.TrimSpace(in.Reason),
			StartsAt:       in.StartsAt,
			EndsAt:         in.EndsAt,
			ScopeServiceID: scopeID,
			Enforcement:    enf,
			CreatedBy:      a.UserID,
		})
		return uerr
	})
	return out, err
}

// DeleteFreeze deletes a change freeze window by id or name.
func (s *Service) DeleteFreeze(ctx context.Context, idOrName string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.ChangeApprove); err != nil {
		return err
	}
	return notFound(db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewChange(q).DeleteFreezeWindow(ctx, a.TenantID, strings.TrimSpace(idOrName))
	}))
}

// --- helpers --------------------------------------------------------------------------------

// emitChange writes an outbox event the notify consumer fans out. Payload is
// deliberately flat and dumb: the consumer never re-reads change tables.
func emitChange(ctx context.Context, q db.Querier, tenantID string, c repo.Change,
	eventType, detail string, recipients []string) error {
	if recipients == nil {
		recipients = []string{}
	}
	if recipients = dedupe(recipients); recipients == nil {
		recipients = []string{}
	}
	payload, _ := json.Marshal(map[string]any{
		"change_id":  c.ID,
		"number":     c.Number,
		"title":      c.ShortDesc,
		"detail":     detail,
		"recipients": append(append([]string{}, recipients...), dig(c)...),
	})
	return repo.NewChange(q).InsertOutbox(ctx, tenantID, "change", c.ID, eventType, payload)
}

// dig adds the owner id to the recipient list (kept separate for readability).
func dig(c repo.Change) []string {
	if c.OwnerID != nil && *c.OwnerID != "" {
		return []string{*c.OwnerID}
	}
	return nil
}

func notFound(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, repo.ErrChangeConflict):
		return fmt.Errorf("%v: %w", err, ErrState)
	case errors.Is(err, repo.ErrChangeNotFound), errors.Is(err, repo.ErrModelNotFound),
		errors.Is(err, repo.ErrReleaseNotFound), errors.Is(err, repo.ErrApprovalNotFound),
		errors.Is(err, repo.ErrStepNotFound), errors.Is(err, repo.ErrFreezeNotFound):
		return fmt.Errorf("%v: %w", err, ErrNotFound)
	default:
		return err
	}
}

// approvalPaperSet is the CAB paper: risk, impact, and the two plans.
// Update refuses those fields while a pending or approved request exists.
func approvalPaperSet(in UpdateInput) bool {
	return in.Risk != nil || in.Impact != nil || in.ImplPlan != nil || in.BackoutPlan != nil
}

func oneOf(v string, set []string) bool {
	for _, x := range set {
		if x == v {
			return true
		}
	}
	return false
}

func riskRank(r string) int {
	switch r {
	case "high":
		return 3
	case "moderate":
		return 2
	default:
		return 1
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}
