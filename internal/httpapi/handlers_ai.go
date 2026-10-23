package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// failAI maps AI-surface errors: a ticket the caller cannot read (or does not
// exist) is a 404, everything else keeps the serverError path (where authz
// refusals already become 403s).
func failAI(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if errors.Is(err, tickets.ErrNotFound) || errors.Is(err, repo.ErrTicketNotFound) || errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "not_found", "no such ticket (or not visible to you)")
		return
	}
	if writeCommonError(w, r, err) {
		return
	}
	s.serverError(w, r, err)
}

// The AI surface. Everything here degrades to keyword engines when no LLM is
// configured, so there is no "not configured" error path to design around.

func (s *Server) handleAIStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"available":   s.AI.Available(),
		"embed_model": s.AI.EmbedModel(),
	})
}

func (s *Server) handleAITriage(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "ref")
	sug, err := s.AI.Triage(r.Context(), ref)
	if err != nil {
		failAI(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, sug)
}

func (s *Server) handleAISimilar(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "ref")
	n, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	hits, err := s.AI.SimilarTickets(r.Context(), ref, aiLimit(n))
	if err != nil {
		failAI(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"similar": hits})
}

func (s *Server) handleAISummary(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "ref")
	out, err := s.AI.Summarize(r.Context(), ref)
	if err != nil {
		failAI(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAISearchArticles(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("text"))
	}
	n, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	hits, err := s.AI.SemanticArticles(r.Context(), q, aiLimit(n))
	if err != nil {
		failAI(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": hits})
}

// aiLimit clamps the optional ?limit= for AI result lists: default 5, range 1..20.
// n == 0 means the parameter was absent.
func aiLimit(n int) int {
	if n == 0 {
		n = 5
	}
	if n < 1 {
		n = 1
	}
	if n > 20 {
		n = 20
	}
	return n
}
