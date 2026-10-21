package httpapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// mountWorkflow registers the ticket-workflow editor writes.
//
// Do not call this from anywhere else. NewRouter owns the mux. The parent
// adds one line inside the signed-in CSRF group (the `auth` router), next
// to GET /ticket-schema:
//
//	srv.mountWorkflow(auth)
//
// That exposes, all requiring admin:* (the service checks admin:* again):
//
//	POST   /api/v1/ticket-workflow/statuses
//	POST   /api/v1/ticket-workflow/fields
//	POST   /api/v1/ticket-workflow/transitions
//	DELETE /api/v1/ticket-workflow/statuses/{key}
//	DELETE /api/v1/ticket-workflow/fields/{type}/{key}
//	DELETE /api/v1/ticket-workflow/transitions/{type}/{from}/{to}
//
// Reads stay on GET /api/v1/ticket-schema.
func (s *Server) mountWorkflow(r chi.Router) {
	r.Post("/ticket-workflow/statuses", s.RequirePerm(authz.AdminAll)(s.handleWorkflowAddStatus))
	r.Post("/ticket-workflow/fields", s.RequirePerm(authz.AdminAll)(s.handleWorkflowAddField))
	r.Post("/ticket-workflow/transitions", s.RequirePerm(authz.AdminAll)(s.handleWorkflowAddTransition))
	r.Delete("/ticket-workflow/statuses/{key}", s.RequirePerm(authz.AdminAll)(s.handleWorkflowDeleteStatus))
	r.Delete("/ticket-workflow/fields/{type}/{key}", s.RequirePerm(authz.AdminAll)(s.handleWorkflowDeleteField))
	r.Delete("/ticket-workflow/transitions/{type}/{from}/{to}", s.RequirePerm(authz.AdminAll)(s.handleWorkflowDeleteTransition))
}

func (s *Server) handleWorkflowAddStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Category  string `json:"category"`
		IsDefault bool   `json:"is_default"`
		IsFinal   bool   `json:"is_final"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	st, err := s.Tickets.AddWorkflowStatus(r.Context(), tickets.WorkflowStatusInput{
		Type: body.Type, Name: body.Name, Category: body.Category,
		IsDefault: body.IsDefault, IsFinal: body.IsFinal,
	})
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, st)
}

func (s *Server) handleWorkflowAddField(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type             string   `json:"type"`
		Key              string   `json:"key"`
		Label            string   `json:"label"`
		Options          []string `json:"options"`
		RequiredOnCreate bool     `json:"required_on_create"`
		ShowInList       bool     `json:"show_in_list"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	field, err := s.Tickets.AddWorkflowField(r.Context(), tickets.WorkflowFieldInput{
		Type: body.Type, Key: body.Key, Label: body.Label, Options: body.Options,
		RequiredOnCreate: body.RequiredOnCreate, ShowInList: body.ShowInList,
	})
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, field)
}

func (s *Server) handleWorkflowAddTransition(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type            string   `json:"type"`
		From            string   `json:"from"`
		To              string   `json:"to"`
		Permission      string   `json:"permission"`
		CommentRequired bool     `json:"comment_required"`
		RequiredFields  []string `json:"required_fields"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	edge, err := s.Tickets.AddWorkflowTransition(r.Context(), tickets.WorkflowTransitionInput{
		Type: body.Type, From: body.From, To: body.To, Permission: body.Permission,
		CommentRequired: body.CommentRequired, RequiredFields: body.RequiredFields,
	})
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, edge)
}

func (s *Server) handleWorkflowDeleteStatus(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteStatus(r.Context(), chi.URLParam(r, "key")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWorkflowDeleteField(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteField(r.Context(), chi.URLParam(r, "type"), chi.URLParam(r, "key")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWorkflowDeleteTransition(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteTransition(r.Context(), chi.URLParam(r, "type"),
		chi.URLParam(r, "from"), chi.URLParam(r, "to")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
