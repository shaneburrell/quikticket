package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/sla"
)

// writeSLAError maps SLA domain errors onto problem+json, same contract as the
// routing mapper next door.
func writeSLAError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, sla.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, sla.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, sla.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	default:
		return false
	}
	return true
}

func failSLA(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeSLAError(w, r, err) {
		s.serverError(w, r, err)
	}
}

// --- policies ------------------------------------------------------------------

func (s *Server) handleSLAPoliciesList(w http.ResponseWriter, r *http.Request) {
	policies, err := s.SLA.ListPolicies(r.Context())
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": policies})
}

func (s *Server) handleSLAPolicyUpsert(w http.ResponseWriter, r *http.Request) {
	var in sla.PolicyInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.SLA.UpsertPolicy(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleSLAPolicyDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.SLA.DeletePolicy(r.Context(), chi.URLParam(r, "id")); err != nil {
		failSLA(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- calendars -----------------------------------------------------------------

func (s *Server) handleSLACalendarsList(w http.ResponseWriter, r *http.Request) {
	cals, err := s.SLA.ListCalendars(r.Context())
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"calendars": cals})
}

func (s *Server) handleSLACalendarUpsert(w http.ResponseWriter, r *http.Request) {
	var in sla.CalendarInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.SLA.UpsertCalendar(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleSLACalendarDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.SLA.DeleteCalendar(r.Context(), chi.URLParam(r, "id")); err != nil {
		failSLA(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- timers, report, recalc ------------------------------------------------------

func (s *Server) handleTicketSLA(w http.ResponseWriter, r *http.Request) {
	timers, err := s.SLA.TicketSLA(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"timers": timers})
}

func (s *Server) handleSLATimers(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		n, ok := queryInt(w, r, "limit")
		if !ok {
			return
		}
		if n > 0 {
			limit = n
		}
	}
	timers, err := s.SLA.Timers(r.Context(), limit)
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"timers": timers})
}

func (s *Server) handleSLAReport(w http.ResponseWriter, r *http.Request) {
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		if n, err := strconv.Atoi(d); err == nil {
			days = n
		}
	}
	report, err := s.SLA.Report(r.Context(), days)
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleSLARecalc(w http.ResponseWriter, r *http.Request) {
	n, err := s.SLA.Recalc(r.Context())
	if err != nil {
		failSLA(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recomputed": n})
}
