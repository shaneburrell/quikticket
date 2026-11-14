package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// headerRequestID is the canonical correlation header for the whole platform.
const headerRequestID = "X-Request-Id"

type reqIDKey struct{}

// RequestID assigns a request id and puts it in the context and response headers.
// A client-supplied X-Request-Id is honored only when the immediate peer is a
// trusted proxy; otherwise the header is ignored and a fresh id is generated.
// Mount this outside Recoverer so a panic log can include the id.
func RequestID(trusted []string) func(http.Handler) http.Handler {
	nets := parseTrustedNets(trusted)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := ""
			if peerTrusted(r, nets) {
				id = r.Header.Get(headerRequestID)
			}
			if !validRequestID(id) {
				id = newRequestID()
			}
			w.Header().Set(headerRequestID, id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), reqIDKey{}, id)))
		})
	}
}

// RequestIDFrom returns the correlation id for logging.
func RequestIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(reqIDKey{}).(string); ok {
		return id
	}
	return ""
}

func newRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func validRequestID(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// parseTrustedNets parses proxy CIDRs. A bare IP is a host route (/32 or /128).
func parseTrustedNets(trusted []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(trusted))
	for _, c := range trusted {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !strings.Contains(c, "/") {
			ip := net.ParseIP(c)
			if ip == nil {
				continue
			}
			if ip.To4() != nil {
				c += "/32"
			} else {
				c += "/128"
			}
		}
		if _, n, err := net.ParseCIDR(c); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

func ipTrusted(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func peerIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}

func peerTrusted(r *http.Request, nets []*net.IPNet) bool {
	return ipTrusted(peerIP(r), nets)
}

// clientFromForwarded walks X-Forwarded-For from the right and returns the
// first hop that is not itself a trusted proxy. The leftmost entry is
// client-supplied and must not be trusted.
func clientFromForwarded(xff string, nets []*net.IPNet) string {
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(parts[i])
		ip := net.ParseIP(hop)
		if ip == nil {
			return ""
		}
		if ipTrusted(ip, nets) {
			continue
		}
		return hop
	}
	return ""
}

// RealIP resolves the client address from X-Forwarded-For when the immediate
// peer is a trusted proxy. Hops are read from the right so a client cannot
// spoof the leftmost entry.
func RealIP(trusted []string) func(http.Handler) http.Handler {
	nets := parseTrustedNets(trusted)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if peerTrusted(r, nets) {
				if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
					if client := clientFromForwarded(xff, nets); client != "" {
						r.RemoteAddr = net.JoinHostPort(client, "0")
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// streamPath is exempt from gzip and the request deadline: compression buffers
// frames and a deadline kills long-lived streams. Prefix match covers SSE
// subpaths and the /mcp streamable-HTTP transport.
func streamPath(path string) bool {
	return strings.HasPrefix(path, "/api/v1/events/stream") || strings.HasPrefix(path, "/mcp")
}

// redactedQueryKeys are OIDC callback parameters that must not land in access logs.
var redactedQueryKeys = map[string]struct{}{
	"code": {}, "state": {}, "token": {}, "access_token": {},
}

func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	changed := false
	for k, vs := range q {
		if _, ok := redactedQueryKeys[k]; !ok {
			continue
		}
		for i := range vs {
			vs[i] = "REDACTED"
		}
		q[k] = vs
		changed = true
	}
	if !changed {
		return raw
	}
	return q.Encode()
}

// statusWriter records the status code and size for access logging.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessLog emits one structured line per request.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			ray := r.Header.Get("CF-Ray")
			client := r.Header.Get("CF-Connecting-IP")
			if client == "" {
				client = r.RemoteAddr
			}
			colo := ""
			if i := strings.LastIndex(ray, "-"); i >= 0 {
				colo = ray[i+1:]
			}
			logger.Info("access",
				"log_type", "access",
				"source", "origin",
				"app", "quikticket",
				"sampled", false,
				"method", r.Method,
				"host", r.Host,
				"path", r.URL.Path,
				"query", redactQuery(r.URL.RawQuery),
				"status", sw.status,
				"bytes", sw.bytes,
				"duration_ms", time.Since(start).Milliseconds(),
				"client_ip", client,
				"remote", r.RemoteAddr,
				"request_id", RequestIDFrom(r.Context()),
				"user_agent", r.UserAgent(),
				"ray_id", ray,
				"country", r.Header.Get("CF-IPCountry"),
				"colo", colo,
			)
		})
	}
}

// Recoverer turns panics into 500 problem responses instead of dropped connections.
func Recoverer(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					logger.Error("panic recovered", "panic", rec, "path", r.URL.Path, "request_id", RequestIDFrom(r.Context()))
					writeProblem(w, r, http.StatusInternalServerError, "internal_error", "internal error")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// SecurityHeaders applies baseline hardening headers for the API origin.
// The API only ever emits JSON, problem+json, YAML, and SSE — so the CSP is
// the tightest possible policy (default-src 'none'); it exists so any file
// upload that smuggles itself into a browser tab (download-as-HTML) cannot
// execute against this origin. hsts is enabled when the deployment advertises
// an https public URL; behind plain http it would be a footgun.
func SecurityHeaders(hsts bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
			if hsts {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// MaxBody caps every request body. The Content-Length check rejects oversized
// declarations without reading a byte; MaxBytesReader catches liars (and
// chunked bodies that grow past the cap mid-stream). Attachment uploads stream
// through this same cap, so memory stays bounded no matter the payload.
func MaxBody(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit {
				writeProblem(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
					fmt.Sprintf("request body exceeds %d bytes", limit))
				return
			}
			if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeTooLarge answers 413 when http.MaxBytesReader rejected the body.
// Other read errors return false so the caller can keep its own mapping.
func writeTooLarge(w http.ResponseWriter, r *http.Request, err error) bool {
	var too *http.MaxBytesError
	if !errors.As(err, &too) {
		return false
	}
	writeProblem(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
		fmt.Sprintf("request body exceeds %d bytes", too.Limit))
	return true
}

// writeProblem renders an RFC 9457 style error body.
func writeProblem(w http.ResponseWriter, r *http.Request, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":       "https://quikticket.dev/errors/" + code,
		"title":      http.StatusText(status),
		"status":     status,
		"code":       code,
		"detail":     detail,
		"request_id": RequestIDFrom(r.Context()),
	})
}
