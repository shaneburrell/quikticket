package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// On-call scheduling (Day 14). Permission mirrors the routing rulebook:
// routing:read to look at rotas, routing:manage to change them — one knob
// per crew, not a new permission per adjacent feature.

func writeOncallError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, oncall.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, oncall.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	default:
		return writeCommonError(w, r, err)
	}
	return true
}

// handleOncallNow: GET /oncall/now — who holds the phone per group.
func (s *Server) handleOncallNow(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Oncall.Now(r.Context())
	if err != nil {
		if !writeOncallError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": rows})
}

// handleOncallList: GET /oncall/shifts?group=&from=&to= (defaults: all groups,
// yesterday → +14 days).
func (s *Server) handleOncallList(w http.ResponseWriter, r *http.Request) {
	var from, to time.Time
	q := r.URL.Query()
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_input", "from must be RFC3339")
			return
		}
		from = t
	}
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_input", "to must be RFC3339")
			return
		}
		to = t
	}
	shifts, err := s.Oncall.List(r.Context(), q.Get("group"), from, to)
	if err != nil {
		if !writeOncallError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	if shifts == nil {
		shifts = []repo.OncallShift{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"shifts": shifts})
}

// handleOncallCreate: POST /oncall/shifts.
func (s *Server) handleOncallCreate(w http.ResponseWriter, r *http.Request) {
	var in oncall.ShiftInput
	if !decodeJSON(w, r, &in) {
		return
	}
	shift, err := s.Oncall.Create(r.Context(), in)
	if err != nil {
		if !writeOncallError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, shift)
}

// handleOncallDelete: DELETE /oncall/shifts/{id}.
func (s *Server) handleOncallDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Oncall.Delete(r.Context(), chi.URLParam(r, "id")); err != nil {
		if !writeOncallError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleOncallExpand: POST /oncall/expand — weekly rota generator.
func (s *Server) handleOncallExpand(w http.ResponseWriter, r *http.Request) {
	var in oncall.ExpandInput
	if !decodeJSON(w, r, &in) {
		return
	}
	shifts, err := s.Oncall.Expand(r.Context(), in)
	if err != nil {
		if !writeOncallError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"shifts": shifts})
}
