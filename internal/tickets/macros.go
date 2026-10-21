package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// MacroActions describes optional field mutations executed when a macro is applied.
type MacroActions struct {
	Status   string   `json:"status,omitempty"`
	Priority string   `json:"priority,omitempty"`
	AddTags  []string `json:"add_tags,omitempty"`
}

// MacroInput is the create/update payload for a canned response macro.
type MacroInput struct {
	Name              string       `json:"name"`
	Visibility        string       `json:"visibility,omitempty"`         // shared | personal
	BodyTemplate      string       `json:"body_template,omitempty"`      // supports {{ticket.number}} etc.
	CommentVisibility string       `json:"comment_visibility,omitempty"` // public | internal
	Actions           MacroActions `json:"actions,omitempty"`
}

// MacroApplicationResult is returned by ApplyMacro (both dry_run and live execution).
type MacroApplicationResult struct {
	MacroName         string       `json:"macro_name"`
	RenderedBody      string       `json:"rendered_body"`
	CommentVisibility string       `json:"comment_visibility"`
	Actions           MacroActions `json:"actions"`
	DryRun            bool         `json:"dry_run"`
	Ticket            *repo.Ticket `json:"ticket,omitempty"`
}

// InterpolateMacro replaces safe placeholders in a macro template with ticket/actor values.
func InterpolateMacro(tmpl string, tkt repo.Ticket, agentName string) string {
	reqName := tkt.RequesterName
	if reqName == "" {
		reqName = "there"
	}
	if agentName == "" {
		agentName = "Support"
	}
	repl := strings.NewReplacer(
		"{{ticket.number}}", tkt.Number,
		"{{ticket.title}}", tkt.Title,
		"{{ticket.status}}", tkt.Status,
		"{{ticket.priority}}", tkt.Priority,
		"{{requester.name}}", reqName,
		"{{agent.name}}", agentName,
	)
	return repl.Replace(tmpl)
}

// ListMacros returns all shared macros and the caller's personal macros.
func (s *Service) ListMacros(ctx context.Context) ([]repo.Macro, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListMacrosForViewer(ctx, a.TenantID, a.UserID, false)
}

// UpsertMacro creates or updates a macro. Shared macros require workflow:manage;
// personal macros require tickets:assign.
func (s *Service) UpsertMacro(ctx context.Context, in MacroInput) (repo.Macro, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.Macro{}, err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return repo.Macro{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return repo.Macro{}, fmt.Errorf("%w: macro name is required", ErrInvalid)
	}
	vis := orDefault(strings.ToLower(in.Visibility), "shared")
	if vis != "shared" && vis != "personal" {
		return repo.Macro{}, fmt.Errorf("%w: visibility must be shared or personal", ErrInvalid)
	}
	if vis == "shared" {
		if err := authz.Require(ctx, authz.RoutingManage); err != nil {
			return repo.Macro{}, err
		}
	}
	cvis := orDefault(strings.ToLower(in.CommentVisibility), "public")
	if cvis != "public" && cvis != "internal" {
		return repo.Macro{}, fmt.Errorf("%w: comment_visibility must be public or internal", ErrInvalid)
	}
	if in.Actions.Priority != "" && !ValidLevel(strings.ToLower(in.Actions.Priority)) {
		return repo.Macro{}, fmt.Errorf("%w: invalid action priority %q", ErrInvalid, in.Actions.Priority)
	}
	actBytes, err := json.Marshal(in.Actions)
	if err != nil {
		return repo.Macro{}, fmt.Errorf("%w: actions: %v", ErrInvalid, err)
	}
	ownerID := a.UserID
	var out repo.Macro
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		existing, getErr := r.GetMacroForViewer(ctx, a.TenantID, name, a.UserID)
		switch {
		case getErr == nil:
			if existing.Visibility != vis {
				return fmt.Errorf("%w: macro name %q is already used by a %s macro", ErrInvalid, name, existing.Visibility)
			}
		case !errors.Is(getErr, repo.ErrMacroNotFound):
			return getErr
		}
		var upsertErr error
		out, upsertErr = r.UpsertMacro(ctx, repo.Macro{
			TenantID:          a.TenantID,
			OwnerID:           &ownerID,
			Name:              name,
			Visibility:        vis,
			BodyTemplate:      strings.TrimSpace(in.BodyTemplate),
			CommentVisibility: cvis,
			Actions:           actBytes,
		})
		if errors.Is(upsertErr, repo.ErrMacroConflict) {
			return fmt.Errorf("%w: macro name %q belongs to another owner", authz.ErrDenied{}, name)
		}
		return upsertErr
	})
	return out, badText(err)
}

// DeleteMacro deletes a macro by ID or name.
func (s *Service) DeleteMacro(ctx context.Context, idOrName string) error {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		m, err := r.GetMacroForViewer(ctx, a.TenantID, strings.TrimSpace(idOrName), a.UserID)
		if errors.Is(err, repo.ErrMacroNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if m.Visibility == "shared" && !g.Allows(authz.RoutingManage) {
			return fmt.Errorf("%w: deleting a shared macro requires %s", authz.ErrDenied{}, authz.RoutingManage)
		}
		return r.DeleteMacroForViewer(ctx, a.TenantID, m.ID, a.UserID)
	})
}

// ApplyMacro renders a macro against a ticket and (when dryRun is false) posts
// the comment and applies any configured priority/tag/status actions.
func (s *Service) ApplyMacro(ctx context.Context, ticketRef, macroRef string, dryRun bool) (MacroApplicationResult, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return MacroApplicationResult{}, err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return MacroApplicationResult{}, err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return MacroApplicationResult{}, err
	}
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return MacroApplicationResult{}, err
	}
	m, err := s.repo(ctx).GetMacroForViewer(ctx, a.TenantID, strings.TrimSpace(macroRef), a.UserID)
	if errors.Is(err, repo.ErrMacroNotFound) {
		return MacroApplicationResult{}, ErrNotFound
	} else if err != nil {
		return MacroApplicationResult{}, err
	}
	var actions MacroActions
	if len(m.Actions) > 0 {
		_ = json.Unmarshal(m.Actions, &actions)
	}
	agentName := a.Name
	if agentName == "" {
		agentName = a.Email
	}
	rendered := InterpolateMacro(m.BodyTemplate, tkt, agentName)
	res := MacroApplicationResult{
		MacroName:         m.Name,
		RenderedBody:      rendered,
		CommentVisibility: m.CommentVisibility,
		Actions:           actions,
		DryRun:            dryRun,
	}
	if dryRun {
		res.Ticket = &tkt
		return res, nil
	}
	if strings.TrimSpace(rendered) != "" {
		kind := "comment"
		if m.CommentVisibility == "internal" {
			kind = "work_note"
		}
		if _, err := s.AddComment(ctx, tkt.ID, rendered, m.CommentVisibility, kind); err != nil {
			return MacroApplicationResult{}, err
		}
	}
	if actions.Priority != "" || len(actions.AddTags) > 0 {
		var patch UpdateInput
		if actions.Priority != "" {
			p := strings.ToLower(actions.Priority)
			patch.Priority = &p
		}
		if len(actions.AddTags) > 0 {
			tags := append([]string{}, tkt.Tags...)
			tags = append(tags, actions.AddTags...)
			cleaned := cleanTags(tags)
			patch.Tags = &cleaned
		}
		if updated, err := s.Update(ctx, tkt.ID, patch); err != nil {
			return MacroApplicationResult{}, err
		} else {
			tkt = updated
		}
	}
	if actions.Status != "" && !strings.EqualFold(actions.Status, tkt.Status) {
		if updated, _, err := s.Transition(ctx, tkt.ID, TransitionInput{
			To:      actions.Status,
			Comment: "applied macro " + m.Name,
		}); err != nil {
			return MacroApplicationResult{}, err
		} else {
			tkt = updated
		}
	} else {
		if refreshed, err := s.Get(ctx, tkt.ID); err == nil {
			tkt = refreshed
		}
	}
	res.Ticket = &tkt
	return res, nil
}

// ---------------------------------------------------------------------------
// Checklists
// ---------------------------------------------------------------------------

// ChecklistInput is the payload for creating or updating a checklist item.
type ChecklistInput struct {
	ID       string `json:"id,omitempty"`
	Title    string `json:"title"`
	Position int    `json:"position"`
	Required bool   `json:"required"`
}

// ListChecklist returns the checklist items on a ticket.
func (s *Service) ListChecklist(ctx context.Context, ticketRef string) ([]repo.ChecklistItem, error) {
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return nil, err
	}
	return s.ListChecklistFor(ctx, tkt)
}

// ListChecklistFor returns the checklist items for an already-fetched ticket.
func (s *Service) ListChecklistFor(ctx context.Context, tkt repo.Ticket) ([]repo.ChecklistItem, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListChecklist(ctx, a.TenantID, tkt.ID)
}

// UpsertChecklistItem adds or updates a checklist item on a ticket.
func (s *Service) UpsertChecklistItem(ctx context.Context, ticketRef string, in ChecklistInput) (repo.ChecklistItem, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.ChecklistItem{}, err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return repo.ChecklistItem{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return repo.ChecklistItem{}, fmt.Errorf("%w: checklist item title is required", ErrInvalid)
	}
	pos := in.Position
	if pos <= 0 {
		pos = 100
	}
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return repo.ChecklistItem{}, err
	}
	var out repo.ChecklistItem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var err error
		out, err = repo.NewTickets(q).AddChecklistItem(ctx, repo.ChecklistItem{
			ID:       strings.TrimSpace(in.ID),
			TenantID: a.TenantID,
			TicketID: tkt.ID,
			Position: pos,
			Title:    title,
			Required: in.Required,
		})
		if errors.Is(err, repo.ErrChecklistNotFound) {
			return ErrNotFound
		}
		return err
	})
	return out, badText(err)
}

// ToggleChecklistItem marks a checklist item completed or incomplete.
func (s *Service) ToggleChecklistItem(ctx context.Context, ticketRef, itemID string, done bool) (repo.ChecklistItem, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.ChecklistItem{}, err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return repo.ChecklistItem{}, err
	}
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return repo.ChecklistItem{}, err
	}
	var out repo.ChecklistItem
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		var err error
		out, err = r.ToggleChecklistItem(ctx, a.TenantID, tkt.ID, strings.TrimSpace(itemID), a.UserID, done, s.clk.Now().UTC())
		if errors.Is(err, repo.ErrChecklistNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		action := "checklist_unchecked"
		if done {
			action = "checklist_checked"
		}
		return r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			action, "checklist", "", out.Title, nil)
	})
	return out, badText(err)
}

// DeleteChecklistItem removes a checklist item from a ticket.
func (s *Service) DeleteChecklistItem(ctx context.Context, ticketRef, itemID string) error {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return err
	}
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		err := repo.NewTickets(q).DeleteChecklistItem(ctx, a.TenantID, tkt.ID, strings.TrimSpace(itemID))
		if errors.Is(err, repo.ErrChecklistNotFound) {
			return ErrNotFound
		}
		return err
	})
}

// ---------------------------------------------------------------------------
// Time Tracking / Work Logs
// ---------------------------------------------------------------------------

// TimeLogInput is the payload for logging time spent on a ticket.
type TimeLogInput struct {
	Minutes  int    `json:"minutes"`
	Billable bool   `json:"billable"`
	WorkDate string `json:"work_date,omitempty"`
	Note     string `json:"note"`
}

// LogTime records a time entry on a ticket and writes an activity + outbox event.
func (s *Service) LogTime(ctx context.Context, ticketRef string, in TimeLogInput) (repo.TimeEntry, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.TimeEntry{}, err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return repo.TimeEntry{}, err
	}
	if in.Minutes <= 0 || in.Minutes > 1440 {
		return repo.TimeEntry{}, fmt.Errorf("%w: minutes must be between 1 and 1440", ErrInvalid)
	}
	workDate := strings.TrimSpace(in.WorkDate)
	if workDate == "" {
		workDate = s.clk.Now().UTC().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", workDate); err != nil {
		return repo.TimeEntry{}, fmt.Errorf("%w: work_date must use YYYY-MM-DD", ErrInvalid)
	}
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return repo.TimeEntry{}, err
	}
	var out repo.TimeEntry
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		var err error
		out, err = r.AddTimeEntry(ctx, repo.TimeEntry{
			TenantID: a.TenantID,
			TicketID: tkt.ID,
			UserID:   a.UserID,
			Minutes:  in.Minutes,
			Billable: in.Billable,
			WorkDate: workDate,
			Note:     strings.TrimSpace(in.Note),
		})
		if err != nil {
			return err
		}
		out.UserName = a.Name
		if out.UserName == "" {
			out.UserName = a.Email
		}
		if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"time_logged", "minutes", "", fmt.Sprintf("%dm", in.Minutes), nil); err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.time_logged",
			Payload:   json.RawMessage(fmt.Sprintf(`{"number":%q,"minutes":%d,"billable":%t,"actor":%q}`, tkt.Number, in.Minutes, in.Billable, a.UserID)),
		})
	})
	return out, badText(err)
}

// ListTimeEntries returns the time entries on a ticket (staff only).
func (s *Service) ListTimeEntries(ctx context.Context, ticketRef string) ([]repo.TimeEntry, error) {
	tkt, err := s.Get(ctx, ticketRef)
	if err != nil {
		return nil, err
	}
	return s.ListTimeEntriesFor(ctx, tkt)
}

// ListTimeEntriesFor returns the time entries for an already-fetched ticket.
func (s *Service) ListTimeEntriesFor(ctx context.Context, tkt repo.Ticket) ([]repo.TimeEntry, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsAssign); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListTimeEntries(ctx, a.TenantID, tkt.ID)
}
