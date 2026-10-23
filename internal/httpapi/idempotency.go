package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// maxIdempotentBody caps what a replayable response stores; anything bigger is
// not worth replaying and is passed through un-stored.
const maxIdempotentBody = 64 << 10

// maxFingerprintBody bounds how much request body is buffered to fingerprint it.
// Larger than this is refused rather than slurped (the old 32MiB cap matched
// the global body limit and let a keyed request pin a huge buffer).
const maxFingerprintBody = 2 << 20

// secretResponsePaths return one-time plaintext credentials. Their response
// bodies are never written to idempotency_keys; a replay answers 409 instead.
// Paths are the routes actually mounted under /api/v1.
var secretResponsePaths = map[string]bool{
	"/api/v1/tokens":        true,
	"/api/v1/auth/invite":   true,
	"/api/v1/imports/users": true,
	"/api/v1/me/mfa/enroll": true,
}

// secretNotStored marks a completed claim whose body must not be replayed.
// The replay response is built by writeProblem so it carries the current request id.
const secretNotStored = "idempotent_secret_not_stored"

const secretReplayDetail = "the original request succeeded but its one-time secret is not retained; repeat it with a new Idempotency-Key"

// requestFingerprint is the SHA-256 of "<raw query>\n<body>". The body is
// buffered and restored so the downstream handler still reads it.
func requestFingerprint(r *http.Request) (string, error) {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxFingerprintBody+1))
		if err != nil {
			return "", err
		}
		if len(b) > maxFingerprintBody {
			return "", errFingerprintTooLarge
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	h := sha256.New()
	h.Write([]byte(r.URL.RawQuery))
	h.Write([]byte("\n"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil)), nil
}

var errFingerprintTooLarge = errors.New("idempotency: request body too large")

// idempotency gives POST mutations replay semantics: a client that sends
// `Idempotency-Key: <k>` and retries (timeout, dropped connection, agent
// retry loop) gets the first attempt's response back instead of a duplicate
// resource. The claim lives in Postgres so every API replica agrees on it.
// Absent header → completely untouched request path.
func (s *Server) idempotency(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) < 8 || len(key) > 200 {
			writeProblem(w, r, http.StatusBadRequest, "invalid_idempotency_key",
				"Idempotency-Key must be 8-200 characters")
			return
		}
		actor, ok := tenant.FromContext(r.Context())
		if !ok || actor.TenantID == "" {
			// nothing to scope the key to; replay needs a principal
			next.ServeHTTP(w, r)
			return
		}
		fingerprint, ferr := requestFingerprint(r)
		if errors.Is(ferr, errFingerprintTooLarge) {
			writeProblem(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
				"request body is too large to use with Idempotency-Key")
			return
		}
		if ferr != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_body", "request body could not be read")
			return
		}
		h := repo.NewHardening(s.Pool)
		claimPath := r.URL.Path
		claim, err := h.IdempotencyClaim(r.Context(), actor.TenantID, actor.UserID, r.Method, claimPath, key, fingerprint)
		switch {
		case errors.Is(err, repo.ErrIdempotencyMismatch):
			writeProblem(w, r, http.StatusUnprocessableEntity, "idempotency_mismatch",
				"this Idempotency-Key was already used with a different request payload")
		case err != nil && errors.Is(err, repo.ErrKeyInProgress):
			writeProblem(w, r, http.StatusConflict, "request_in_progress",
				"a request with this Idempotency-Key is still running")
		case err != nil:
			s.serverError(w, r, err)
		case claim.Replay:
			w.Header().Set("Idempotent-Replay", "true")
			if claim.Body == secretNotStored {
				writeProblem(w, r, http.StatusConflict, secretNotStored, secretReplayDetail)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(claim.Status)
			_, _ = w.Write([]byte(claim.Body))
		case claim.Completing:
			rec := &recorder{dst: w, h: make(http.Header), buf: &bytes.Buffer{}}
			// a panic further down unwinds through here; release the claim so a
			// retry is not poisoned by the corpse of this attempt
			finished := false
			defer func() {
				if !finished {
					_ = h.IdempotencyRelease(context.WithoutCancel(r.Context()), claim.ID)
				}
			}()
			next.ServeHTTP(rec, r)
			finished = true
			if rec.status == 0 {
				rec.status = http.StatusOK
			}
			// Oversized or failed responses are not replayed. The client already
			// has the full body when the recorder switched to passthrough; otherwise
			// write it now. The stored copy is never larger than maxIdempotentBody.
			if rec.passthrough || rec.status >= http.StatusInternalServerError {
				_ = h.IdempotencyRelease(context.WithoutCancel(r.Context()), claim.ID)
				if !rec.passthrough {
					rec.writeTo(w)
				}
				return
			}
			storedStatus, storedBody := rec.status, rec.buf.String()
			if secretResponsePaths[strings.TrimSuffix(r.URL.Path, "/")] && rec.status < http.StatusMultipleChoices {
				// Never persist a one-time plaintext credential. The first caller
				// still gets the real response; a replay is told why it is gone.
				storedStatus, storedBody = http.StatusConflict, secretNotStored
			}
			if err := h.IdempotencyComplete(context.WithoutCancel(r.Context()), claim.ID, storedStatus, storedBody); err != nil {
				s.Logger.Error("idempotency complete", "err", err)
			}
			if !rec.passthrough {
				rec.writeTo(w)
			}
		default:
			s.serverError(w, r, err)
		}
	})
}

// recorder captures a response for later replay. Bodies that fit in
// maxIdempotentBody stay buffered until the claim is stored, then the full
// buffer is written to the client. Anything larger is flushed through to the
// client immediately and is not stored — the cap applies only to the replay copy.
type recorder struct {
	dst         http.ResponseWriter
	h           http.Header
	status      int
	buf         *bytes.Buffer
	passthrough bool
}

func (r *recorder) Header() http.Header {
	if r.passthrough {
		return r.dst.Header()
	}
	return r.h
}

func (r *recorder) WriteHeader(code int) {
	if r.status != 0 {
		return
	}
	r.status = code
	if r.passthrough {
		r.dst.WriteHeader(code)
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if !r.passthrough && r.buf.Len()+len(p) > maxIdempotentBody {
		r.promote()
	}
	if r.passthrough {
		return r.dst.Write(p)
	}
	r.buf.Write(p)
	return len(p), nil
}

// promote sends the buffered response to the client and stops capturing.
// Called once the body exceeds the replay cap so the client still sees every byte.
func (r *recorder) promote() {
	if r.passthrough {
		return
	}
	r.passthrough = true
	dst := r.dst.Header()
	for k, vs := range r.h {
		dst[k] = append([]string(nil), vs...)
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.dst.WriteHeader(r.status)
	if r.buf.Len() > 0 {
		_, _ = r.dst.Write(r.buf.Bytes())
		r.buf.Reset()
	}
}

func (r *recorder) writeTo(w http.ResponseWriter) {
	for _, k := range []string{"Content-Type", "Location"} {
		if v := r.h.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(r.buf.Bytes())
}

func (r *recorder) Flush() {
	if r.passthrough {
		if f, ok := r.dst.(http.Flusher); ok {
			f.Flush()
		}
	}
}
