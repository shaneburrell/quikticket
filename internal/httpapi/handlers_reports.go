package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/tickets"
)

// CSAT rating: POST writes the caller's score, GET returns the caller's score
// plus the ticket average. "Only the requester may rate" lives in the service,
// so MCP gets the same rule for free.

func (s *Server) handleRateTicket(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Score   int    `json:"score"`
		Comment string `json:"comment"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	rating, err := s.Tickets.Rate(r.Context(), chi.URLParam(r, "id"), body.Score, body.Comment)
	if err != nil {
		if errors.Is(err, tickets.ErrNotRater) {
			writeProblem(w, r, http.StatusForbidden, "not_rater", err.Error())
			return
		}
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"rating": rating})
}

func (s *Server) handleGetRating(w http.ResponseWriter, r *http.Request) {
	view, err := s.Tickets.GetRating(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleReportSummary answers GET /reports/summary?days=N.
func (s *Server) handleReportSummary(w http.ResponseWriter, r *http.Request) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 365 {
			writeProblem(w, r, http.StatusBadRequest, "invalid_days", "days must be 1..365")
			return
		}
		days = n
	}
	sum, err := s.Reports.Summary(r.Context(), days)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// handleReportScorecards answers GET /reports/scorecards?days=N — the Day-14
// per-agent performance view behind the same permission as the summary.
func (s *Server) handleReportScorecards(w http.ResponseWriter, r *http.Request) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 365 {
			writeProblem(w, r, http.StatusBadRequest, "invalid_days", "days must be 1..365")
			return
		}
		days = n
	}
	out, err := s.Reports.Scorecards(r.Context(), days)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
