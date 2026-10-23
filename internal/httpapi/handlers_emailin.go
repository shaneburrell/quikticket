package httpapi

import (
	"net/http"
)

// handleEmailIngestions lists the inbound e-mail ledger (what arrived, what
// it became). Staff-only read — the service re-checks tickets:read_all, the
// route gate just keeps problem responses tidy.
func (s *Server) handleEmailIngestions(w http.ResponseWriter, r *http.Request) {
	if s.EmailIn == nil {
		writeProblem(w, r, http.StatusNotFound, "not_found", "e-mail gateway not mounted")
		return
	}
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	items, err := s.EmailIn.ListIngestions(r.Context(), limit)
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ingestions": items})
}
