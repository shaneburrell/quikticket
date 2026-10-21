package httpapi

import (
	"net/http"
)

// handleTenantExport returns the whole-tenant data bundle (GDPR / exit
// portability). JSON inline by default so API and MCP clients see the same
// shape; ?download=1 adds the attachment header for a browser download.
func (s *Server) handleTenantExport(w http.ResponseWriter, r *http.Request) {
	if s.Export == nil {
		writeProblem(w, r, http.StatusNotFound, "not_found", "export service not mounted")
		return
	}
	bundle, err := s.Export.Tenant(r.Context())
	if err != nil {
		fail(w, r, s, err)
		return
	}
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="quikticket-export.json"`)
	}
	writeJSON(w, http.StatusOK, bundle)
}
