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
const maxFingerprintBody = 32 << 20

// secretResponsePaths return one-time plaintext credentials. Their response
// bodies are never written to idempotency_keys; a replay answers 409 instead.
var secretResponsePaths = map[string]bool{
	"/api/v1/tokens":        true,
	"/api/v1/auth/tokens":   true,
	"/api/v1/auth/invite":   true,
	"/api/v1/auth/invites":  true,
	"/api/v1/me/mfa/enroll": true,
}

// secretReplayBody is what a replay of a secret-bearing request answers with.
const secretReplayBody = `{"type":"about:blank","title":"Conflict","status":409,"code":"idempotent_secret_not_stored",` +
	`"detail":"the original request succeeded but its one-time secret is not retained; repeat it with a new Idempotency-Key"}` + "\n"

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
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Idempotent-Replay", "true")
			w.WriteHeader(claim.Status)
			_, _ = w.Write([]byte(claim.Body))
		case claim.Completing:
			rec := &recorder{h: http.Header{}, buf: &bytes.Buffer{}}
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
			for _, k := range []string{"Content-Type", "Location"} {
				if v := rec.h.Get(k); v != "" {
					w.Header().Set(k, v)
				}
			}
			if rec.status >= http.StatusInternalServerError || rec.buf.Len() > maxIdempotentBody {
				// server-side failures must not be cached for replay
				_ = h.IdempotencyRelease(context.WithoutCancel(r.Context()), claim.ID)
				w.WriteHeader(rec.status)
				_, _ = w.Write(rec.buf.Bytes())
				return
			}
			storedStatus, storedBody := rec.status, rec.buf.String()
			if secretResponsePaths[strings.TrimSuffix(r.URL.Path, "/")] && rec.status < http.StatusMultipleChoices {
				// Never persist a one-time plaintext credential. The first caller
				// still gets the real response; a replay is told why it is gone.
				storedStatus, storedBody = http.StatusConflict, secretReplayBody
			}
			if err := h.IdempotencyComplete(context.WithoutCancel(r.Context()), claim.ID, storedStatus, storedBody); err != nil {
				s.Logger.Error("idempotency complete", "err", err)
			}
			w.WriteHeader(rec.status)
			_, _ = w.Write(rec.buf.Bytes())
		default:
			s.serverError(w, r, err)
		}
	})
}

// recorder captures a response for later replay; only the essentials are kept
// (status, JSON body, Content-Type/Location), which is all a retrying client
// needs to see the same answer twice.
type recorder struct {
	h      http.Header
	status int
	buf    *bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.h }

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.buf.Len() <= maxIdempotentBody {
		r.buf.Write(p)
	}
	return len(p), nil
}

func (r *recorder) Flush() {}
