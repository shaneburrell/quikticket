package httpapi

import (
	"net/http"
)

// handleOnboardingStatus returns the live setup checklist for the caller's
// tenant. Counts only — the checklist cannot leak row contents because it
// never reads any.
func (s *Server) handleOnboardingStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.Onboarding.Status(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
