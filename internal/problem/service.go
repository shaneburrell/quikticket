// Package problem implements ITIL problem management (root-cause records with
// 5-whys + fishbone RCA evidence and known-error promotion) and major-incident
// handling (declarations, stakeholder comms log, post-incident review
// tracking). Like every domain the authz check lives here — REST and MCP call
// these same methods, so neither can do more than the other.
package problem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

var (
	ErrInvalid  = errors.New("problem: invalid input")
	ErrNotFound = errors.New("problem: not found")
	ErrNoActor  = errors.New("problem: no actor in context")
	ErrState    = errors.New("problem: illegal transition")
	ErrGuard    = errors.New("problem: guard failed")
)

// ticketAPI is the slice of tickets.Service alert automation is allowed to
// drive. Create and Transition own numbering, the default status, workflow,
// activity, outbox, routing, and SLA — alert ingest must not insert tickets
// itself.
type ticketAPI interface {
	Create(ctx context.Context, in tickets.CreateInput) (repo.Ticket, error)
	Transition(ctx context.Context, idOrNumber string, in tickets.TransitionInput) (repo.Ticket, tickets.TransitionView, error)
}

type Service struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	logger  *slog.Logger
	tickets ticketAPI
	clock   clock.Clock
}

func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger.With("component", "problem"), clock: clock.Real{}}
}

// SetTickets installs the shared ticket service (the one with routing and SLA
// hooks). When unset, alert automation builds a ticket service on the same
// pool so creates and transitions still go through the workflow.
func (s *Service) SetTickets(t ticketAPI) { s.tickets = t }

// WithClock swaps the clock (tests).
func (s *Service) WithClock(c clock.Clock) *Service {
	if c == nil {
		c = clock.Real{}
	}
	s.clock = c
	return s
}

func (s *Service) now() time.Time {
	if s.clock == nil {
		return clock.Real{}.Now()
	}
	return s.clock.Now()
}

func (s *Service) ticketSvc() ticketAPI {
	if s.tickets != nil {
		return s.tickets
	}
	return tickets.New(s.cfg, s.pool, s.logger)
}

func (s *Service) repo(ctx context.Context) *repo.ProblemRoutes {
	return repo.NewProblem(db.QuerierFrom(ctx, s.pool))
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, ErrNoActor
	}
	return a, nil
}

func orStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// refErr wraps unresolved ticket/KB references in ErrNotFound (keeping the
// repo sentinel in the chain) so every caller gets a 404, not a 500.
func refErr(err error) error {
	if errors.Is(err, repo.ErrTicketRef) || errors.Is(err, repo.ErrKBRef) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

func oneOf(v string, set []string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// --- state machine -----------------------------------------------------------------

var transitions = map[string][]string{
	"new":         {"assess", "closed"},
	"assess":      {"investigate", "new", "closed"},
	"investigate": {"fix", "assess", "closed"},
	"fix":         {"known_error", "investigate", "closed"},
	"known_error": {"closed", "fix"},
	"closed":      {},
}

func canTransition(from, to string) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

var severities = []string{"critical", "high", "medium", "low"}

// --- inputs ------------------------------------------------------------------------

type CreateInput struct {
	Title     string              `json:"title"`
	Severity  string              `json:"severity,omitempty"`
	Detection string              `json:"detection_method,omitempty"`
	Cause     string              `json:"cause,omitempty"`
	Owner     string              `json:"owner,omitempty"` // user id or email
	Tickets   []string            `json:"tickets,omitempty"`
	FiveWhys  []repo.Why          `json:"five_whys,omitempty"`
	Fishbone  map[string][]string `json:"fishbone,omitempty"`
}

type UpdateInput struct {
	Title     *string `json:"title,omitempty"`
	Severity  *string `json:"severity,omitempty"`
	Detection *string `json:"detection_method,omitempty"`
	Cause     *string `json:"cause,omitempty"`
	ChangeRef *string `json:"change_ref,omitempty"`
	Owner     *string `json:"owner,omitempty"` // "" clears
}

type TransitionInput struct {
	To string `json:"to"`
}

type DeclareInput struct {
	Ticket    string `json:"ticket"` // ticket id or INC- number
	Severity  string `json:"severity"`
	Impact    string `json:"impact_statement,omitempty"`
	Commander string `json:"commander,omitempty"` // user id or email; defaults to actor
}

type CommInput struct {
	Kind string `json:"kind,omitempty"` // internal|stakeholder|public
	Body string `json:"body"`
}

// --- problems ----------------------------------------------------------------------

func (s *Service) Create(ctx context.Context, in CreateInput) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return repo.Problem{}, fmt.Errorf("problem: title is required: %w", ErrInvalid)
	}
	sev := orStr(in.Severity, "medium")
	if !oneOf(sev, severities) {
		return repo.Problem{}, fmt.Errorf("problem: severity must be critical|high|medium|low: %w", ErrInvalid)
	}
	p := repo.Problem{
		Title: strings.TrimSpace(in.Title), Severity: sev, Detection: in.Detection,
		Cause: in.Cause, FiveWhys: in.FiveWhys, Fishbone: in.Fishbone,
	}
	var tickets []string
	var ownerID string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		ownerID, err = r.ResolveUserRef(ctx, a.TenantID, in.Owner)
		if err != nil {
			return err
		}
		p.OwnerID = ownerID
		number, err := r.NextNumber(ctx, a.TenantID)
		if err != nil {
			return err
		}
		p.Number = number
		if err := r.InsertProblem(ctx, &p, a.TenantID, a.UserID); err != nil {
			return err
		}
		for _, ref := range in.Tickets {
			tid, err := r.ResolveTicketID(ctx, a.TenantID, ref)
			if err != nil {
				return err
			}
			if err := r.LinkTicket(ctx, a.TenantID, p.ID, tid); err != nil {
				return err
			}
			tickets = append(tickets, tid)
		}
		return r.AppendOutbox(ctx, a.TenantID, "problem", p.ID, "problem.created",
			mustJSON(map[string]any{
				"id": p.ID, "number": p.Number, "title": p.Title,
				"actor": a.UserID, "created_by": a.UserID,
				"owner_id": ownerID, "reporter_id": a.UserID,
			}))
	})
	if err != nil {
		return repo.Problem{}, refErr(err)
	}
	s.logger.Info("problem created", "number", p.Number, "actor", a.Email)
	return s.Get(ctx, p.ID)
}

func (s *Service) Get(ctx context.Context, ref string) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemRead); err != nil {
		return repo.Problem{}, err
	}
	p, err := s.repo(ctx).GetProblem(ctx, a.TenantID, ref)
	if errors.Is(err, repo.ErrProblemNotFound) {
		return p, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return p, err
}

func (s *Service) Search(ctx context.Context, status, severity, text string, limit int) ([]repo.Problem, int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := authz.Require(ctx, authz.ProblemRead); err != nil {
		return nil, 0, err
	}
	if status != "" && !oneOf(status, []string{"new", "assess", "investigate", "fix", "known_error", "closed"}) {
		return nil, 0, fmt.Errorf("problem: unknown status %q: %w", status, ErrInvalid)
	}
	if severity != "" && !oneOf(severity, severities) {
		return nil, 0, fmt.Errorf("problem: unknown severity %q: %w", severity, ErrInvalid)
	}
	return s.repo(ctx).SearchProblems(ctx, repo.ProblemFilter{
		TenantID: a.TenantID, Status: status, Severity: severity, Text: text, Limit: limit,
	})
}

func (s *Service) Update(ctx context.Context, ref string, in UpdateInput) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.Status == "closed" {
			return fmt.Errorf("closed problems are immutable: %w", ErrState)
		}
		fields := map[string]any{}
		if in.Title != nil {
			if strings.TrimSpace(*in.Title) == "" {
				return fmt.Errorf("problem: title cannot be empty: %w", ErrInvalid)
			}
			fields["title"] = strings.TrimSpace(*in.Title)
		}
		if in.Severity != nil {
			if !oneOf(*in.Severity, severities) {
				return fmt.Errorf("problem: severity must be critical|high|medium|low: %w", ErrInvalid)
			}
			fields["severity"] = *in.Severity
		}
		if in.Detection != nil {
			fields["detection_method"] = *in.Detection
		}
		if in.Cause != nil {
			fields["cause"] = *in.Cause
		}
		if in.ChangeRef != nil {
			fields["change_ref"] = *in.ChangeRef
		}
		if in.Owner != nil {
			oid, err := r.ResolveUserRef(ctx, a.TenantID, *in.Owner)
			if err != nil {
				return err
			}
			fields["owner_id"] = oid
		}
		out, err = r.UpdateProblem(ctx, a.TenantID, cur.ID, fields)
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

// AddWhy appends one 5-whys step; "5" is a guideline, not a cap.
func (s *Service) AddWhy(ctx context.Context, ref string, w repo.Why) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	if strings.TrimSpace(w.Question) == "" || strings.TrimSpace(w.Answer) == "" {
		return repo.Problem{}, fmt.Errorf("problem: why needs question and answer: %w", ErrInvalid)
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.Status == "closed" {
			return fmt.Errorf("closed problems are immutable: %w", ErrState)
		}
		out, err = r.AppendWhy(ctx, a.TenantID, cur.ID, repo.Why{
			Question: strings.TrimSpace(w.Question), Answer: strings.TrimSpace(w.Answer)})
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

func (s *Service) SetFishbone(ctx context.Context, ref string, fish map[string][]string) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	for cat, causes := range fish {
		if strings.TrimSpace(cat) == "" || len(causes) == 0 {
			return repo.Problem{}, fmt.Errorf("problem: fishbone category %q needs at least one cause: %w", cat, ErrInvalid)
		}
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.Status == "closed" {
			return fmt.Errorf("closed problems are immutable: %w", ErrState)
		}
		out, err = r.SetFishbone(ctx, a.TenantID, cur.ID, fish)
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

// Transition moves the problem state; guards encode "no closing without a
// documented root cause" and "no known_error without a KB article".
func (s *Service) Transition(ctx context.Context, ref string, in TransitionInput) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if !canTransition(cur.Status, in.To) {
			return fmt.Errorf("problem: %s → %s: %w", cur.Status, in.To, ErrState)
		}
		switch in.To {
		case "fix":
			if strings.TrimSpace(cur.Cause) == "" {
				return fmt.Errorf("moving to fix needs the documented cause (cause field): %w", ErrGuard)
			}
		case "known_error":
			if cur.KnownErrArt == "" {
				return fmt.Errorf("known_error needs a linked KB article (problem_attach_known_error): %w", ErrGuard)
			}
		case "closed":
			if strings.TrimSpace(cur.Cause) == "" {
				return fmt.Errorf("closing needs the root cause documented (even 'no root cause found'): %w", ErrGuard)
			}
		}
		out, err = r.TransitionProblem(ctx, a.TenantID, cur.ID, in.To)
		if err != nil {
			return err
		}
		recipients := r.ProblemAudience(ctx, a.TenantID, cur.ID, a.UserID)
		return r.AppendOutbox(ctx, a.TenantID, "problem", cur.ID, "problem.transitioned",
			mustJSON(map[string]any{
				"id": cur.ID, "number": cur.Number, "title": cur.Title,
				"detail":     "moved to " + in.To,
				"recipients": recipients,
			}))
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

func (s *Service) LinkTicket(ctx context.Context, ref, ticketRef string) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		tid, err := r.ResolveTicketID(ctx, a.TenantID, ticketRef)
		if err != nil {
			return err
		}
		if err := r.LinkTicket(ctx, a.TenantID, cur.ID, tid); err != nil {
			return err
		}
		out, err = r.GetProblem(ctx, a.TenantID, cur.ID)
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, refErr(err)
}

func (s *Service) UnlinkTicket(ctx context.Context, ref, ticketRef string) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		tid, err := r.ResolveTicketID(ctx, a.TenantID, ticketRef)
		if err != nil {
			return err
		}
		if err := r.UnlinkTicket(ctx, a.TenantID, cur.ID, tid); err != nil {
			return err
		}
		out, err = r.GetProblem(ctx, a.TenantID, cur.ID)
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, refErr(err)
}

// AttachKnownError links a KB article, promotes its kind to known_error, and
// records it on the problem — one transaction, so no half-promotions.
func (s *Service) AttachKnownError(ctx context.Context, ref, articleRef string) (repo.Problem, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Problem{}, err
	}
	if err := authz.Require(ctx, authz.ProblemWrite); err != nil {
		return repo.Problem{}, err
	}
	var out repo.Problem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockProblem(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetProblem(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.Status == "closed" {
			return fmt.Errorf("closed problems are immutable: %w", ErrState)
		}
		aid, err := r.ResolveKBArticleID(ctx, a.TenantID, articleRef)
		if err != nil {
			return err
		}
		if err := r.MarkKnownError(ctx, a.TenantID, aid); err != nil {
			return err
		}
		out, err = r.UpdateProblem(ctx, a.TenantID, cur.ID, map[string]any{"known_error_article_id": aid})
		return err
	})
	if errors.Is(err, repo.ErrProblemNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, refErr(err)
}

// --- major incidents -----------------------------------------------------------------

func (s *Service) Declare(ctx context.Context, in DeclareInput) (repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if err := authz.Require(ctx, authz.IncidentManage); err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if !oneOf(in.Severity, severities) {
		return repo.IncidentDeclaration{}, fmt.Errorf("problem: severity must be critical|high|medium|low: %w", ErrInvalid)
	}
	var out repo.IncidentDeclaration
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		tid, err := r.ResolveTicketID(ctx, a.TenantID, in.Ticket)
		if err != nil {
			return err
		}
		cmdr, err := r.ResolveUserRef(ctx, a.TenantID, orStr(in.Commander, a.UserID))
		if err != nil {
			return err
		}
		out, err = r.DeclareIncident(ctx, a.TenantID, tid, a.UserID, in.Severity, in.Impact, cmdr)
		if err != nil {
			return err
		}
		recipients := r.IncidentAudience(ctx, a.TenantID, tid, out.ID, a.UserID)
		return r.AppendOutbox(ctx, a.TenantID, "incident", out.ID, "incident.declared",
			mustJSON(map[string]any{
				"id": out.ID, "number": out.TicketNumber, "title": out.TicketTitle,
				"detail":     "declared a " + in.Severity + " major incident",
				"recipients": recipients,
			}))
	})
	if errors.Is(err, repo.ErrAlreadyDeclared) {
		return out, fmt.Errorf("%s: %w", in.Ticket, repo.ErrAlreadyDeclared)
	}
	if errors.Is(err, repo.ErrTicketRef) {
		return out, fmt.Errorf("%s: %w", in.Ticket, ErrNotFound)
	}
	if err == nil {
		s.logger.Info("major incident declared", "ticket", out.TicketNumber, "actor", a.Email)
	}
	return out, err
}

var commKinds = []string{"internal", "stakeholder", "public"}

func (s *Service) PostComm(ctx context.Context, ref string, in CommInput) (repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if err := authz.Require(ctx, authz.IncidentManage); err != nil {
		return repo.IncidentDeclaration{}, err
	}
	kind := orStr(in.Kind, "stakeholder")
	if !oneOf(kind, commKinds) {
		return repo.IncidentDeclaration{}, fmt.Errorf("problem: comm kind must be internal|stakeholder|public: %w", ErrInvalid)
	}
	if strings.TrimSpace(in.Body) == "" {
		return repo.IncidentDeclaration{}, fmt.Errorf("problem: comm body is required: %w", ErrInvalid)
	}
	var out repo.IncidentDeclaration
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		cur, err := r.GetIncident(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if _, err := r.PostComm(ctx, a.TenantID, cur.ID, a.UserID, kind, strings.TrimSpace(in.Body)); err != nil {
			return err
		}
		recipients := r.IncidentAudience(ctx, a.TenantID, cur.TicketID, cur.ID, a.UserID)
		detail := kind + " update posted"
		if err := r.AppendOutbox(ctx, a.TenantID, "incident", cur.ID, "incident.comms",
			mustJSON(map[string]any{
				"id": cur.ID, "number": cur.TicketNumber, "title": cur.TicketTitle,
				"detail": detail, "recipients": recipients,
			})); err != nil {
			return err
		}
		out, err = r.GetIncident(ctx, a.TenantID, cur.ID)
		return err
	})
	if errors.Is(err, repo.ErrIncidentNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

func (s *Service) ResolveIncident(ctx context.Context, ref string) (repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if err := authz.Require(ctx, authz.IncidentManage); err != nil {
		return repo.IncidentDeclaration{}, err
	}
	var out repo.IncidentDeclaration
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockIncident(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetIncident(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.ResolvedAt != nil {
			return fmt.Errorf("incident already resolved: %w", ErrState)
		}
		out, err = r.ResolveIncident(ctx, a.TenantID, cur.ID)
		if errors.Is(err, repo.ErrIncidentState) {
			return fmt.Errorf("incident already resolved: %w", ErrState)
		}
		if err != nil {
			return err
		}
		recipients := r.IncidentAudience(ctx, a.TenantID, cur.TicketID, cur.ID, a.UserID)
		return r.AppendOutbox(ctx, a.TenantID, "incident", cur.ID, "incident.resolved",
			mustJSON(map[string]any{
				"id": cur.ID, "number": cur.TicketNumber, "title": cur.TicketTitle,
				"detail": "major incident resolved — PIR pending", "recipients": recipients,
			}))
	})
	if errors.Is(err, repo.ErrIncidentNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

// CompletePIR locks in the post-incident review: notes required, once only.
func (s *Service) CompletePIR(ctx context.Context, ref, notes string) (repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if err := authz.Require(ctx, authz.IncidentManage); err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if strings.TrimSpace(notes) == "" {
		return repo.IncidentDeclaration{}, fmt.Errorf("problem: PIR needs review notes: %w", ErrGuard)
	}
	var out repo.IncidentDeclaration
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if err := r.LockIncident(ctx, a.TenantID, ref); err != nil {
			return err
		}
		cur, err := r.GetIncident(ctx, a.TenantID, ref)
		if err != nil {
			return err
		}
		if cur.PIRStatus == "complete" {
			return fmt.Errorf("PIR already complete: %w", ErrState)
		}
		out, err = r.CompletePIR(ctx, a.TenantID, cur.ID, a.UserID, notes)
		if errors.Is(err, repo.ErrIncidentState) {
			return fmt.Errorf("PIR already complete: %w", ErrState)
		}
		if err != nil {
			return err
		}
		recipients := r.IncidentAudience(ctx, a.TenantID, cur.TicketID, cur.ID, a.UserID)
		return r.AppendOutbox(ctx, a.TenantID, "incident", cur.ID, "incident.pir_completed",
			mustJSON(map[string]any{
				"id": cur.ID, "number": cur.TicketNumber, "title": cur.TicketTitle,
				"detail": "post-incident review completed", "recipients": recipients,
			}))
	})
	if errors.Is(err, repo.ErrIncidentNotFound) {
		return out, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return out, err
}

func (s *Service) GetIncident(ctx context.Context, ref string) (repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.IncidentDeclaration{}, err
	}
	if err := authz.Require(ctx, authz.ProblemRead); err != nil {
		return repo.IncidentDeclaration{}, err
	}
	d, err := s.repo(ctx).GetIncident(ctx, a.TenantID, ref)
	if errors.Is(err, repo.ErrIncidentNotFound) {
		return d, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return d, err
}

func (s *Service) ListIncidents(ctx context.Context, openPIRs bool) ([]repo.IncidentDeclaration, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ProblemRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListIncidents(ctx, a.TenantID, openPIRs)
}

// --- monitoring alerts & portal status ---------------------------------------------

// AlertIngestInput is the webhook/MCP payload for inbound monitoring alerts.
type AlertIngestInput struct {
	Fingerprint string          `json:"fingerprint"`
	Source      string          `json:"source,omitempty"`
	Status      string          `json:"status,omitempty"` // firing|resolved
	Severity    string          `json:"severity,omitempty"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	CI          string          `json:"ci,omitempty"` // CI id, sys_id, or name
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// ListAlerts returns the tenant's monitoring alerts filtered by status.
func (s *Service) ListAlerts(ctx context.Context, status string) ([]repo.MonitoringAlert, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.ProblemRead); err != nil {
		return nil, err
	}
	st := strings.ToLower(strings.TrimSpace(status))
	if st != "" && !oneOf(st, []string{"firing", "acknowledged", "resolved"}) {
		return nil, fmt.Errorf("problem: alert status must be firing|acknowledged|resolved: %w", ErrInvalid)
	}
	return s.repo(ctx).ListAlerts(ctx, a.TenantID, st)
}

// IngestAlert deduplicates inbound monitoring alerts by (tenant_id, fingerprint).
// Firing alerts create or update the alert and ensure an open incident ticket is
// attached; resolved alerts mark the alert resolved and auto-resolve its linked incident.
func (s *Service) IngestAlert(ctx context.Context, in AlertIngestInput) (repo.MonitoringAlert, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.MonitoringAlert{}, err
	}
	if err := requireAlertWrite(ctx); err != nil {
		return repo.MonitoringAlert{}, err
	}
	fp := strings.TrimSpace(in.Fingerprint)
	if fp == "" {
		return repo.MonitoringAlert{}, fmt.Errorf("problem: alert fingerprint is required: %w", ErrInvalid)
	}
	st := strings.ToLower(strings.TrimSpace(orStr(in.Status, "firing")))
	if !oneOf(st, []string{"firing", "resolved"}) {
		return repo.MonitoringAlert{}, fmt.Errorf("problem: alert status must be firing|resolved: %w", ErrInvalid)
	}
	sev := strings.ToLower(strings.TrimSpace(orStr(in.Severity, "high")))
	if !oneOf(sev, severities) {
		return repo.MonitoringAlert{}, fmt.Errorf("problem: alert severity must be critical|high|medium|low: %w", ErrInvalid)
	}
	src := strings.TrimSpace(orStr(in.Source, "webhook"))
	title := strings.TrimSpace(orStr(in.Title, "Monitoring alert "+fp))
	if n := utf8.RuneCountInString(title); n < alertTitleMin || n > alertTitleMax {
		return repo.MonitoringAlert{}, fmt.Errorf("problem: alert title must be %d-%d characters: %w",
			alertTitleMin, alertTitleMax, ErrInvalid)
	}
	var out repo.MonitoringAlert
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewProblem(q)
		if st == "resolved" {
			resolved, rerr := r.ResolveAlert(ctx, a.TenantID, fp)
			if rerr != nil {
				return rerr
			}
			if resolved.TicketID != "" {
				if err := s.resolveAlertTicket(ctx, a, resolved.TicketID, fp); err != nil {
					return err
				}
			}
			out = resolved
			return nil
		}
		prev, perr := r.GetAlertByFingerprint(ctx, a.TenantID, fp)
		if perr != nil && !errors.Is(perr, repo.ErrAlertNotFound) {
			return perr
		}
		ciID, err := r.ResolveCIRef(ctx, a.TenantID, in.CI)
		if err != nil {
			return err
		}
		alert, _, err := r.UpsertFiringAlert(ctx, a.TenantID, repo.MonitoringAlert{
			Fingerprint: fp,
			Source:      src,
			Severity:    sev,
			Title:       title,
			Description: strings.TrimSpace(in.Description),
			CIID:        ciID,
		}, in.Payload)
		if err != nil {
			return err
		}
		// Ensure an open incident ticket is linked. A fingerprint that was
		// auto-resolved inside the dampening window reopens that incident
		// instead of minting another one.
		needTicket := alert.TicketID == ""
		if !needTicket {
			tStatus, serr := r.TicketStatus(ctx, a.TenantID, alert.TicketID)
			switch {
			case errors.Is(serr, repo.ErrTicketRef):
				needTicket = true
			case serr != nil:
				return serr
			case oneOf(tStatus, []string{"resolved", "closed", "canceled"}):
				needTicket = true
			}
		}
		if needTicket && s.withinAlertDampening(prev) {
			cat, cerr := s.ticketCategory(ctx, a.TenantID, prev.TicketID)
			if cerr != nil {
				return cerr
			}
			if cat == "resolved" {
				if err := s.reopenAlertTicket(ctx, a, prev.TicketID, fp); err != nil {
					return err
				}
				if alert.TicketID != prev.TicketID {
					if err := r.AttachAlertTicket(ctx, a.TenantID, alert.ID, prev.TicketID, ciID); err != nil {
						return err
					}
				}
				alert, err = r.GetAlert(ctx, a.TenantID, alert.ID)
				if err != nil {
					return err
				}
				needTicket = false
			}
		}
		if needTicket {
			tkt, err := s.openAlertTicket(ctx, a, title, strings.TrimSpace(in.Description), sev)
			if err != nil {
				return err
			}
			if err := r.AttachAlertTicket(ctx, a.TenantID, alert.ID, tkt.ID, ciID); err != nil {
				return err
			}
			alert, err = r.GetAlert(ctx, a.TenantID, alert.ID)
			if err != nil {
				return err
			}
		}
		out = alert
		return nil
	})
	if errors.Is(err, repo.ErrAlertNotFound) {
		return out, fmt.Errorf("%s: %w", fp, ErrNotFound)
	}
	return out, err
}

// AcknowledgeAlert marks a firing alert as acknowledged so on-call engineers know it is owned.
func (s *Service) AcknowledgeAlert(ctx context.Context, idOrFingerprint string) (repo.MonitoringAlert, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.MonitoringAlert{}, err
	}
	if err := requireAlertWrite(ctx); err != nil {
		return repo.MonitoringAlert{}, err
	}
	var out repo.MonitoringAlert
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var aerr error
		out, aerr = repo.NewProblem(q).AcknowledgeAlert(ctx, a.TenantID, strings.TrimSpace(idOrFingerprint))
		return aerr
	})
	if errors.Is(err, repo.ErrAlertNotFound) {
		return out, fmt.Errorf("%s: %w", idOrFingerprint, ErrNotFound)
	}
	if errors.Is(err, repo.ErrAlertState) {
		return out, fmt.Errorf("%s: alert already resolved: %w", idOrFingerprint, ErrState)
	}
	return out, err
}

const (
	alertTitleMin = 3
	alertTitleMax = 300
)

// requireAlertWrite gates alert ingestion/acknowledgement on problem:write or
// incident:declare; requesters (tickets:create only) must not forge or clear
// production monitoring alerts.
func requireAlertWrite(ctx context.Context) error {
	if authz.Can(ctx, authz.IncidentManage) {
		return nil
	}
	return authz.Require(ctx, authz.ProblemWrite)
}

// PortalStatus returns business service health and active major incidents for the self-service portal.
func (s *Service) PortalStatus(ctx context.Context) (repo.PortalStatus, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.PortalStatus{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.PortalStatus{}, err
	}
	return s.repo(ctx).GetPortalStatus(ctx, a.TenantID, a.UserID)
}

// MarkIncidentAffected records that the calling user is affected by an active major incident ("+1")
// and adds them as a watcher on the incident ticket so they receive resolution updates without
// opening a duplicate ticket.
func (s *Service) MarkIncidentAffected(ctx context.Context, ref string) (int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return 0, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return 0, err
	}
	var count int
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var merr error
		count, merr = repo.NewProblem(q).MarkIncidentAffected(ctx, a.TenantID, strings.TrimSpace(ref), a.UserID)
		return merr
	})
	if errors.Is(err, repo.ErrIncidentNotFound) {
		return 0, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	if errors.Is(err, repo.ErrIncidentState) {
		return 0, fmt.Errorf("%s: incident already resolved: %w", ref, ErrState)
	}
	return count, err
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}
