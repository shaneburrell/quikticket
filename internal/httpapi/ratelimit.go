package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shaneburrell/quikticket/internal/tenant"
)

// limiter is a token bucket per principal. Buckets refill continuously, so a
// caller that idles gets a fresh burst and a caller that hammers gets throttled
// smoothly instead of in fixed-window cliffs. This is per-process state on
// purpose: with 2-3 API replicas behind a load balancer a per-instance budget
// of N still means worst-case ~3N, which is a fine guard-rail for an MVP; a
// shared Redis bucket would be the Kubernetes-day upgrade and nothing about
// the middleware contract changes when that swap happens.
type limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	lastGC  time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// The limiter is consulted before authentication and is keyed by a raw bearer
// hash, so an attacker can mint a new bucket per request. Cap the map and
// drop idle buckets on a short interval instead of retaining them for an hour.
const (
	maxRateBuckets = 8192
	rateGCInterval = 30 * time.Second
	rateBucketIdle = 2 * time.Minute
)

func newLimiter() *limiter {
	return &limiter{buckets: map[string]*bucket{}}
}

// allow consumes one token for key if the bucket has one. rps <= 0 disables
// limiting entirely (always allow, no state kept). A new key is refused when
// the bucket map is already at maxRateBuckets so the map cannot grow without bound.
func (l *limiter) allow(key string, rps float64, burst int, now time.Time) bool {
	if rps <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastGC.IsZero() || now.Sub(l.lastGC) > rateGCInterval {
		l.gcLocked(now)
	}
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= maxRateBuckets {
			l.gcLocked(now)
		}
		if len(l.buckets) >= maxRateBuckets {
			return false
		}
		b = &bucket{tokens: float64(burst), last: now}
		l.buckets[key] = b
	}
	// refill
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * rps
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (l *limiter) gcLocked(now time.Time) {
	for k, v := range l.buckets {
		if now.Sub(v.last) > rateBucketIdle {
			delete(l.buckets, k)
		}
	}
	l.lastGC = now
}

// RateKeyPrincipal meters authenticated callers: one bucket per API token (a
// leaked token cannot spam beyond its own budget), else per user for sessions.
// Anonymous requests return "" and are covered by the IP bucket instead.
func RateKeyPrincipal(r *http.Request) string {
	if a, ok := tenant.FromContext(r.Context()); ok {
		if a.TokenID != "" {
			return "t:" + a.TokenID
		}
		if a.UserID != "" {
			return "u:" + a.UserID
		}
	}
	return ""
}

// RateKeyIP meters the socket. Coarser but it catches unauthenticated noise
// before it costs a database round trip.
func RateKeyIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "ip:" + host
}

// RateKeyMCP buckets MCP traffic by bearer token (hashed — the raw token must
// not leak into logs or map keys), falling back to the IP for anonymous
// streams when token requirement is off.
func RateKeyMCP(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") && len(h) > 14 {
		sum := sha256.Sum256([]byte(h[7:]))
		return "mcp:" + hex.EncodeToString(sum[:8])
	}
	return RateKeyIP(r)
}

// RateLimit throttles by a caller-chosen key function. When fn returns "" the
// request is unlimited (health endpoints, or anonymous traffic when the
// operator only wants to meter principals).
func (s *Server) RateLimit(rps float64, burst int, fn func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := fn(r)
			if key == "" || s.limiter.allow(key, rps, burst, time.Now()) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Retry-After", "1")
			writeProblem(w, r, http.StatusTooManyRequests, "rate_limited",
				"too many requests for this principal; slow down and retry shortly")
		})
	}
}
