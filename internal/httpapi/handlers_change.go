package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// writeChangeError maps change-domain errors onto problem+json. Guards and
// illegal transitions are conflicts (409): the state moved, not the request.
func writeChangeError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, repo.ErrNotCandidate):
		writeProblem(w, r, http.StatusForbidden, "not_approver", err.Error())
	case errors.Is(err, change.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, change.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, change.ErrState), errors.Is(err, change.ErrGuard):
		writeProblem(w, r, http.StatusConflict, "state_conflict", err.Error())
	case errors.Is(err, change.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	default:
		return false
	}
	return true
}

func failChange(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeChangeError(w, r, err) {
		s.serverError(w, r, err)
	}
}

func (s *Server) handleChangeCreate(w http.ResponseWriter, r *http.Request) {
	var in change.CreateInput
	if !decodeJSON(w, r, &in) {
		return
	}
	c, err := s.Change.Create(r.Context(), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) handleChangeSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	owner, err := ownerFilter(q.Get("owner"), s.actorID(r))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	cs, total, err := s.Change.Search(r.Context(), repo.ChangeFilter{
		Q: q.Get("q"), State: q.Get("state"), Kind: q.Get("kind"),
		Risk: q.Get("risk"), CI: q.Get("ci"), OwnerID: owner,
		Release: q.Get("release"), Limit: limit, Offset: offset,
	})
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": cs, "total": total})
}

func (s *Server) handleChangeGet(w http.ResponseWriter, r *http.Request) {
	c, err := s.Change.Get(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleChangeUpdate(w http.ResponseWriter, r *http.Request) {
	var in change.UpdateInput
	if !decodeJSON(w, r, &in) {
		return
	}
	c, err := s.Change.Update(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleChangeDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Change.Delete(r.Context(), chi.URLParam(r, "ref")); err != nil {
		failChange(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleChangeTransition(w http.ResponseWriter, r *http.Request) {
	var in change.TransitionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	c, err := s.Change.Transition(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleChangeSubmit(w http.ResponseWriter, r *http.Request) {
	c, err := s.Change.Submit(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleChangeApprovals(w http.ResponseWriter, r *http.Request) {
	req, err := s.Change.Approvals(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) decisionFor(approve bool) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Comment string `json:"comment"`
		}
		if r.ContentLength > 0 {
			if !decodeJSON(w, r, &body) {
				return
			}
		}
		req, outcome, err := s.Change.Decide(r.Context(), chi.URLParam(r, "ref"), approve, body.Comment)
		if err != nil {
			failChange(w, r, s, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"request": req, "outcome": outcome})
	}
}

func (s *Server) handleChangeConflicts(w http.ResponseWriter, r *http.Request) {
	rep, err := s.Change.Conflicts(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleChangeCIs(w http.ResponseWriter, r *http.Request) {
	cis, err := s.Change.CIs(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cis": cis})
}

func (s *Server) handleChangeAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Change.Audit(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit": rows})
}

func (s *Server) handleApprovalsPending(w http.ResponseWriter, r *http.Request) {
	items, err := s.Change.MyApprovals(r.Context())
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": items})
}

// --- models + releases -------------------------------------------------------------

func (s *Server) handleChangeModelsList(w http.ResponseWriter, r *http.Request) {
	ms, err := s.Change.ListModels(r.Context())
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": ms})
}

func (s *Server) handleChangeModelUpsert(w http.ResponseWriter, r *http.Request) {
	var in change.ModelInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.Change.UpsertModel(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleChangeModelDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Change.DeleteModel(r.Context(), chi.URLParam(r, "id")); err != nil {
		failChange(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReleasesList(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Change.ListReleases(r.Context())
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": rs})
}

func (s *Server) handleReleaseUpsert(w http.ResponseWriter, r *http.Request) {
	var in change.ReleaseInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.Change.UpsertRelease(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleReleaseDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Change.DeleteRelease(r.Context(), chi.URLParam(r, "id")); err != nil {
		failChange(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleChangeFreezesList(w http.ResponseWriter, r *http.Request) {
	fs, err := s.Change.ListFreezes(r.Context())
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"freezes": fs})
}

func (s *Server) handleChangeFreezeUpsert(w http.ResponseWriter, r *http.Request) {
	var in change.FreezeInput
	if !decodeJSON(w, r, &in) {
		return
	}
	f, err := s.Change.UpsertFreeze(r.Context(), in)
	if err != nil {
		failChange(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

func (s *Server) handleChangeFreezeDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Change.DeleteFreeze(r.Context(), chi.URLParam(r, "id")); err != nil {
		failChange(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
