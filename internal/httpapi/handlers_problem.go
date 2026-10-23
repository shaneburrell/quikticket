package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// writeProblemError maps problem-domain errors onto problem+json. Guards and
// illegal transitions are conflicts (409) — the state moved, not the request.
func writeProblemError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, problem.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, problem.ErrNotFound), errors.Is(err, repo.ErrNotLinked):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, problem.ErrState), errors.Is(err, problem.ErrGuard),
		errors.Is(err, repo.ErrAlreadyDeclared):
		writeProblem(w, r, http.StatusConflict, "state_conflict", err.Error())
	case errors.Is(err, problem.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	default:
		return writeCommonError(w, r, err)
	}
	return true
}

func failProb(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeProblemError(w, r, err) {
		s.serverError(w, r, err)
	}
}

// --- problems ----------------------------------------------------------------------

func (s *Server) handleProblemCreate(w http.ResponseWriter, r *http.Request) {
	var in problem.CreateInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.Create(r.Context(), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleProblemSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	ps, total, err := s.Problem.Search(r.Context(), q.Get("status"), q.Get("severity"), q.Get("q"), limit)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"problems": ps, "total": total})
}

func (s *Server) handleProblemGet(w http.ResponseWriter, r *http.Request) {
	p, err := s.Problem.Get(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemUpdate(w http.ResponseWriter, r *http.Request) {
	var in problem.UpdateInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.Update(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemTransition(w http.ResponseWriter, r *http.Request) {
	var in problem.TransitionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.Transition(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemWhy(w http.ResponseWriter, r *http.Request) {
	var in repo.Why
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.AddWhy(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemFishbone(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Categories map[string][]string `json:"categories"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.SetFishbone(r.Context(), chi.URLParam(r, "ref"), in.Categories)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemLink(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Ticket string `json:"ticket"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.LinkTicket(r.Context(), chi.URLParam(r, "ref"), in.Ticket)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemUnlink(w http.ResponseWriter, r *http.Request) {
	p, err := s.Problem.UnlinkTicket(r.Context(), chi.URLParam(r, "ref"), chi.URLParam(r, "ticketRef"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleProblemKnownError(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Article string `json:"article"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Problem.AttachKnownError(r.Context(), chi.URLParam(r, "ref"), in.Article)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// --- major incidents -----------------------------------------------------------------

func (s *Server) handleIncidentDeclare(w http.ResponseWriter, r *http.Request) {
	var in problem.DeclareInput
	if !decodeJSON(w, r, &in) {
		return
	}
	d, err := s.Problem.Declare(r.Context(), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) handleIncidentList(w http.ResponseWriter, r *http.Request) {
	ds, err := s.Problem.ListIncidents(r.Context(), r.URL.Query().Get("pir") == "open")
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"incidents": ds, "total": len(ds)})
}

func (s *Server) handleIncidentGet(w http.ResponseWriter, r *http.Request) {
	d, err := s.Problem.GetIncident(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleIncidentComm(w http.ResponseWriter, r *http.Request) {
	var in problem.CommInput
	if !decodeJSON(w, r, &in) {
		return
	}
	d, err := s.Problem.PostComm(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleIncidentResolve(w http.ResponseWriter, r *http.Request) {
	d, err := s.Problem.ResolveIncident(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleIncidentPIR(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Notes string `json:"notes"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	d, err := s.Problem.CompletePIR(r.Context(), chi.URLParam(r, "ref"), in.Notes)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleIncidentAffected(w http.ResponseWriter, r *http.Request) {
	count, err := s.Problem.MarkIncidentAffected(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"affected_count": count})
}

func (s *Server) handlePortalStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.Problem.PortalStatus(r.Context())
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleAlertsList(w http.ResponseWriter, r *http.Request) {
	items, err := s.Problem.ListAlerts(r.Context(), r.URL.Query().Get("status"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": items, "total": len(items)})
}

func (s *Server) handleAlertIngest(w http.ResponseWriter, r *http.Request) {
	var in problem.AlertIngestInput
	if !decodeJSON(w, r, &in) {
		return
	}
	out, err := s.Problem.IngestAlert(r.Context(), in)
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAlertAcknowledge(w http.ResponseWriter, r *http.Request) {
	out, err := s.Problem.AcknowledgeAlert(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		failProb(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
