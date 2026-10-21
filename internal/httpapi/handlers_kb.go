package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func writeKBError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, kb.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, kb.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, kb.ErrState):
		writeProblem(w, r, http.StatusConflict, "state_conflict", err.Error())
	default:
		return writeCommonError(w, r, err)
	}
	return true
}

func failKB(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeKBError(w, r, err) {
		s.serverError(w, r, err)
	}
}

func (s *Server) handleKBSpaceUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Description string `json:"description"`
		IsPrivate   bool   `json:"is_private"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.KB.UpsertSpace(r.Context(), chi.URLParam(r, "name"), in.Description, in.IsPrivate)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleKBSpaces(w http.ResponseWriter, r *http.Request) {
	spaces, err := s.KB.ListSpaces(r.Context())
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": spaces})
}

func (s *Server) handleKBArticleCreate(w http.ResponseWriter, r *http.Request) {
	var in kb.ArticleInput
	if !decodeJSON(w, r, &in) {
		return
	}
	art, err := s.KB.CreateArticle(r.Context(), in)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, art)
}

func (s *Server) handleKBArticleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	f := kb.SearchFilter{
		Space: q.Get("space"), Q: q.Get("q"), CI: q.Get("ci"),
		Semantic: q.Get("semantic") == "true", Limit: limit, Offst: offset,
	}
	arts, total, err := s.KB.Search(r.Context(), f)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"articles": arts, "total": total})
}

func (s *Server) handleKBArticleGet(w http.ResponseWriter, r *http.Request) {
	art, err := s.KB.Get(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, art)
}

func (s *Server) handleKBArticleUpdate(w http.ResponseWriter, r *http.Request) {
	var in kb.ArticleInput
	if !decodeJSON(w, r, &in) {
		return
	}
	art, err := s.KB.UpdateArticle(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, art)
}

func (s *Server) handleKBArticleTransition(w http.ResponseWriter, r *http.Request) {
	var in struct {
		To string `json:"to"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	art, err := s.KB.Transition(r.Context(), chi.URLParam(r, "ref"), in.To)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, art)
}

func (s *Server) handleKBArticleVersions(w http.ResponseWriter, r *http.Request) {
	vers, err := s.KB.Versions(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": vers})
}

func (s *Server) handleKBArticleVote(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Helpful bool `json:"helpful"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.KB.Vote(r.Context(), chi.URLParam(r, "ref"), in.Helpful); err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": true})
}

func (s *Server) handleKBDeadLinks(w http.ResponseWriter, r *http.Request) {
	rows, err := s.KB.DeadLinks(r.Context())
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dead_links": rows})
}

func (s *Server) handleKBSuggest(w http.ResponseWriter, r *http.Request) {
	text := r.URL.Query().Get("text")
	k := 0
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		k = n
	}
	arts, err := s.KB.SuggestForText(r.Context(), text, k)
	if err != nil {
		failKB(w, r, s, err)
		return
	}
	if arts == nil {
		arts = []repo.KBArticle{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"articles": arts})
}
