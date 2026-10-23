package httpapi

import (
	"io"
	"net/http"
	"strings"

	"github.com/shaneburrell/quikticket/internal/imports"
)

// Bulk CSV imports. The body is the CSV itself (text/csv), which keeps the
// web form, curl and MCP byte-identical. ?dry_run=1 reports per-row verdicts
// without writing anything.

func (s *Server) handleImportUsers(w http.ResponseWriter, r *http.Request) {
	body, ok := csvBody(w, r)
	if !ok {
		return
	}
	rep, err := s.Imports.ImportUsers(r.Context(), strings.NewReader(body), r.URL.Query().Get("dry_run") == "1")
	writeImport(w, r, s, rep, err)
}

func (s *Server) handleImportTickets(w http.ResponseWriter, r *http.Request) {
	body, ok := csvBody(w, r)
	if !ok {
		return
	}
	rep, err := s.Imports.ImportTickets(r.Context(), strings.NewReader(body), r.URL.Query().Get("dry_run") == "1")
	writeImport(w, r, s, rep, err)
}

func csvBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		if writeTooLarge(w, r, err) {
			return "", false
		}
		writeProblem(w, r, http.StatusBadRequest, "bad_body", "could not read CSV body (1 MiB max)")
		return "", false
	}
	return string(raw), true
}

func writeImport(w http.ResponseWriter, r *http.Request, s *Server, rep imports.Report, err error) {
	if err != nil {
		fail(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
