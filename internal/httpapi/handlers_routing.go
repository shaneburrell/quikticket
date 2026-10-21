package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// writeRoutingError maps routing/notify domain errors onto problem+json.
func writeRoutingError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, routing.ErrInvalid), errors.Is(err, notify.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, repo.ErrGroupNotFound),
		errors.Is(err, repo.ErrQueueNotFound),
		errors.Is(err, repo.ErrRuleNotFound),
		errors.Is(err, repo.ErrEndpointNotFound),
		errors.Is(err, repo.ErrNotificationNotFound),
		errors.Is(err, repo.ErrTicketNotFound),
		errors.Is(err, tickets.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, features.ErrFeatureDisabled):
		writeProblem(w, r, http.StatusForbidden, "feature_disabled", err.Error())
	case errors.Is(err, notify.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	default:
		return false
	}
	return true
}

func fail(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeRoutingError(w, r, err) {
		s.serverError(w, r, err)
	}
}

// ---------------------------------------------------------------------------
// Groups
// ---------------------------------------------------------------------------

func (s *Server) handleGroupsList(w http.ResponseWriter, r *http.Request) {
	groups, err := s.Routing.ListGroups(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func (s *Server) handleGroupWorkload(w http.ResponseWriter, r *http.Request) {
	details, err := s.Routing.Workload(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": details})
}

func (s *Server) handleGroupGet(w http.ResponseWriter, r *http.Request) {
	detail, err := s.Routing.GetGroup(r.Context(), chi.URLParam(r, "key"))
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

type groupRequest struct {
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Strategy    string               `json:"strategy,omitempty"`
	OnCall      json.RawMessage      `json:"on_call,omitempty"`
	IsActive    *bool                `json:"is_active,omitempty"`
	Members     []routing.MemberSpec `json:"members,omitempty"`
}

func (s *Server) handleGroupUpsert(w http.ResponseWriter, r *http.Request) {
	var in groupRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	name := in.Name
	if name == "" {
		name = chi.URLParam(r, "key")
	}
	detail, err := s.Routing.UpsertGroup(r.Context(), name, routing.GroupInput{
		Description: in.Description, Strategy: in.Strategy, OnCall: in.OnCall,
		IsActive: in.IsActive, Members: in.Members,
	})
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// ---------------------------------------------------------------------------
// Queues
// ---------------------------------------------------------------------------

func (s *Server) handleQueuesList(w http.ResponseWriter, r *http.Request) {
	queues, err := s.Routing.ListQueues(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queues": queues})
}

type queueRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Group       string `json:"group,omitempty"`
	Sort        int    `json:"sort,omitempty"`
	IsActive    *bool  `json:"is_active,omitempty"`
	Restricted  *bool  `json:"restricted,omitempty"`
}

func (s *Server) handleQueueUpsert(w http.ResponseWriter, r *http.Request) {
	var in queueRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	name := in.Name
	if name == "" {
		name = chi.URLParam(r, "key")
	}
	q, err := s.Routing.UpsertQueue(r.Context(), name, routing.QueueInput{
		Description: in.Description, Group: in.Group, Sort: in.Sort,
		IsActive: in.IsActive, Restricted: in.Restricted,
	})
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Server) handleQueueDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Routing.DeleteQueue(r.Context(), chi.URLParam(r, "id")); err != nil {
		fail(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Routing rules
// ---------------------------------------------------------------------------

func (s *Server) handleRulesList(w http.ResponseWriter, r *http.Request) {
	rules, err := s.Routing.ListRules(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

type ruleRequest struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Sort        int             `json:"sort,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
	StopOnMatch *bool           `json:"stop_on_match,omitempty"`
	Conditions  json.RawMessage `json:"conditions,omitempty"`
	Actions     routing.Actions `json:"actions"`
}

func (s *Server) handleRuleUpsert(w http.ResponseWriter, r *http.Request) {
	var in ruleRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	name := in.Name
	if name == "" {
		name = chi.URLParam(r, "key")
	}
	rule, err := s.Routing.UpsertRule(r.Context(), name, routing.RuleInput{
		Description: in.Description, Sort: in.Sort, IsActive: in.IsActive,
		StopOnMatch: in.StopOnMatch, Conditions: in.Conditions, Actions: in.Actions,
	})
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleRuleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Routing.DeleteRule(r.Context(), chi.URLParam(r, "id")); err != nil {
		fail(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Outbound webhooks
// ---------------------------------------------------------------------------

func (s *Server) handleWebhooksList(w http.ResponseWriter, r *http.Request) {
	hooks, err := s.Notify.ListWebhooks(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": hooks})
}

type webhookRequest struct {
	Name     string   `json:"name"`
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	Events   []string `json:"events,omitempty"`
	Platform string   `json:"platform,omitempty"`
	IsActive *bool    `json:"is_active,omitempty"`
}

func (s *Server) handleWebhookUpsert(w http.ResponseWriter, r *http.Request) {
	var in webhookRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	name := in.Name
	if name == "" {
		name = chi.URLParam(r, "key")
	}
	hook, err := s.Notify.UpsertWebhook(r.Context(), name, notify.WebhookInput{
		URL: in.URL, Secret: in.Secret, Events: in.Events, Platform: in.Platform, IsActive: in.IsActive,
	})
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, hook)
}

func (s *Server) handleWebhookDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Notify.DeleteWebhook(r.Context(), chi.URLParam(r, "id")); err != nil {
		fail(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Inbox & preferences
// ---------------------------------------------------------------------------

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	unread := r.URL.Query().Get("unread") == "true"
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := json.Number(v).Int64(); err == nil {
			limit = int(n)
		}
	}
	items, count, err := s.Notify.Inbox(r.Context(), unread, limit)
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "unread": count})
}

func (s *Server) handleInboxMarkRead(w http.ResponseWriter, r *http.Request) {
	if err := s.Notify.MarkRead(r.Context(), chi.URLParam(r, "id")); err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleInboxMarkAll(w http.ResponseWriter, r *http.Request) {
	n, err := s.Notify.MarkAllRead(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"marked": n})
}

func (s *Server) handlePrefsGet(w http.ResponseWriter, r *http.Request) {
	prefs, err := s.Notify.GetPrefs(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

func (s *Server) handlePrefsSet(w http.ResponseWriter, r *http.Request) {
	var in notify.PrefsInput
	if !decodeJSON(w, r, &in) {
		return
	}
	prefs, err := s.Notify.SetPrefs(r.Context(), in)
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

// handleEventStream serves the SSE feed behind the bell.
func (s *Server) handleEventStream(w http.ResponseWriter, r *http.Request) {
	s.Notify.Stream(w, r)
}

// ---------------------------------------------------------------------------
// Automations, Dry-run simulation & Ticket explainability
// ---------------------------------------------------------------------------

func (s *Server) handleAutomationsList(w http.ResponseWriter, r *http.Request) {
	rules, err := s.Routing.ListAutomations(r.Context(), r.URL.Query().Get("trigger"))
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"automations": rules})
}

func (s *Server) handleAutomationUpsert(w http.ResponseWriter, r *http.Request) {
	var in routing.AutomationInput
	if !decodeJSON(w, r, &in) {
		return
	}
	rule, err := s.Routing.UpsertAutomation(r.Context(), in)
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleAutomationDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Routing.DeleteAutomation(r.Context(), chi.URLParam(r, "id")); err != nil {
		fail(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRoutingSimulate(w http.ResponseWriter, r *http.Request) {
	var in routing.SimulateInput
	if !decodeJSON(w, r, &in) {
		return
	}
	res, err := s.Routing.SimulateRouting(r.Context(), in)
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTicketExplain(w http.ResponseWriter, r *http.Request) {
	res, err := s.Routing.ExplainTicket(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
