package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/features"
)

// Feature flags: the list is readable by any signed-in caller (the state is
// not secret — the UI needs it to hide what is off); toggling needs
// feature:manage, and the registry decides what exists at all.

func (s *Server) handleFeaturesList(w http.ResponseWriter, r *http.Request) {
	views, err := s.Features.List(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"features": views})
}

func (s *Server) handleFeatureSet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled bool   `json:"enabled"`
		Note    string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {enabled, note?}")
		return
	}
	if err := s.Features.Set(r.Context(), chi.URLParam(r, "key"), in.Enabled, in.Note); err != nil {
		if errors.Is(err, features.ErrUnknownFlag) {
			writeProblem(w, r, http.StatusBadRequest, "unknown_flag", err.Error())
			return
		}
		fail(w, r, s, err)
		return
	}
	// Echo the merged state so callers never guess what took effect.
	views, err := s.Features.List(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"features": views})
}
