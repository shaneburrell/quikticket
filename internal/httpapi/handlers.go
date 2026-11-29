package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/openapi"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/version"
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// serverError is the single exit for "we did not expect this": the client gets a
// problem+json with the request id, the detail stays in the log.
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	// A service-level authorization refusal is a real 403, not a server bug:
	// middleware permissions can be broader than what a specific transition
	// requires (e.g. kb:write lets you submit for review, publishing needs
	// kb:publish). Catch those before logging them as failures.
	var denied authz.ErrDenied
	if errors.As(err, &denied) {
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
		return
	}
	if errors.Is(err, authz.ErrNoActor) {
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
		return
	}
	s.Logger.Error("request failed",
		"err", err, "path", r.URL.Path, "method", r.Method, "request_id", RequestIDFrom(r.Context()))
	writeProblem(w, r, http.StatusInternalServerError, "internal_error", "the request could not be completed")
}

// handleHealthz is liveness: the process is up and the mux is serving.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleReadyz is readiness: the database answers.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	err := db.Ready(r.Context(), s.Pool)
	if err != nil {
		s.Metrics.ProbesOK.WithLabelValues("postgres").Set(0)
		s.Logger.Error("readiness probe failed", "err", err, "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusServiceUnavailable, "db_unreachable", "the database is not reachable")
		return
	}
	s.Metrics.ProbesOK.WithLabelValues("postgres").Set(1)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "dependencies": map[string]string{"postgres": "ok"}})
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, version.AsJSON())
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"pong": true, "time": time.Now().UTC()})
}

// handleOpenAPI serves the embedded OpenAPI 3.1 document. The ETag is the
// sha256 of the bytes, so a contract nobody changed costs a client 304.
func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	sum := sha256.Sum256(openapi.Spec)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Cache-Control", "public, max-age=60")
	// strings.Trim would strip any run of 'W' and '/' from both ends; the weak
	// validator marker is a single exact prefix.
	if match := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("If-None-Match")), `W/`); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(openapi.Spec)
}

// handleWhoami lives in handlers_auth.go: identity only exists once the auth
// middleware has run, and that file owns every identity-facing endpoint.

// handleStats is a smoke-test surface proving migrations + seed worked.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	stats, err := repo.BootStats(r.Context(), s.Pool)
	if err != nil {
		// Raw driver errors can name tables, hosts and credentials; keep them in the log.
		s.Logger.Error("stats query failed", "err", err, "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusBadGateway, "db_error", "the database could not be queried")
		return
	}
	writeJSON(w, http.StatusOK, stats)
}
