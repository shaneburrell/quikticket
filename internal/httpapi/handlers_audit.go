package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// Day 11 governance surface: read the trail, export it, verify the chain.
// The trail itself is only appended to by the services whose actions it
// records, so there is deliberately no write endpoint here.

func auditQueryFrom(r *http.Request) (audit.Query, error) {
	q := audit.Query{
		ActorID:  r.URL.Query().Get("actor"),
		Entity:   r.URL.Query().Get("entity"),
		EntityID: r.URL.Query().Get("entity_id"),
		Action:   r.URL.Query().Get("action"),
		Cursor:   r.URL.Query().Get("cursor"),
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			return q, &auditQueryError{"limit must be 1..500"}
		}
		q.Limit = n
	}
	// The cursor is server-minted (RFC3339Nano|uuid); anything else must fail
	// as a bad filter, not a failed ::timestamptz/::uuid cast deep in SQL.
	if q.Cursor != "" {
		ts, id, ok := strings.Cut(q.Cursor, "|")
		if !ok {
			return q, &auditQueryError{"invalid cursor"}
		}
		if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
			return q, &auditQueryError{"invalid cursor"}
		}
		if _, err := uuid.Parse(id); err != nil {
			return q, &auditQueryError{"invalid cursor"}
		}
	}
	for key, dst := range map[string]**time.Time{"from": &q.From, "to": &q.To} {
		if raw := r.URL.Query().Get(key); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return q, &auditQueryError{key + " must be RFC3339"}
			}
			tt := t
			*dst = &tt
		}
	}
	return q, nil
}

type auditQueryError struct{ msg string }

func (e *auditQueryError) Error() string { return e.msg }

func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	q, err := auditQueryFrom(r)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	entries, next, err := s.Audit.List(r.Context(), q)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if entries == nil {
		entries = []repo.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":     entries,
		"next_cursor": next,
	})
}

func (s *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	q, err := auditQueryFrom(r)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="audit-trail.csv"`)
	if _, err := s.Audit.WriteCSV(r.Context(), q, w); err != nil {
		// Headers are already out; all we can do is shout into the stream.
		s.serverError(w, r, err)
	}
}

func (s *Server) handleAuditVerify(w http.ResponseWriter, r *http.Request) {
	report, err := s.Audit.Verify(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
