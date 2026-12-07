package httpapi

// The rotation-proof path lives in the authn service, but the seam users
// actually hit is this handler: it must carry {password} or {code} down into
// EnrollMFA. When the handler dropped the proof, every service test stayed
// green while a confirmed user could never replace their authenticator —
// a lost phone meant a permanent lockout. This test drives the whole
// lifecycle over HTTP so the wiring itself is guarded.

import (
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- test computes RFC 6238 codes the same way authenticators do
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// totpFor mirrors authn's TOTP (RFC 6238, SHA1, 30s, ±1 step) well enough
// for a code generated at the current step (plus an optional step offset).
func totpFor(t *testing.T, secret string, delta ...int64) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	step := time.Now().Unix() / 30
	if len(delta) > 0 {
		step += delta[0]
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return strings6(code % 1000000)
}

func strings6(n uint32) string {
	digits := []byte("000000")
	for i := 5; i >= 0; i-- {
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits)
}

func TestMFAEnrollRotationThroughHTTP(t *testing.T) {
	h := newAuthHarness(t)
	h.cfg.Flags.MFA = true
	slug, email, password := h.makeTenantUser("agent")

	resp, body := h.login(slug, email, password)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status %d", resp.StatusCode)
	}
	cookie := sessionCookie(resp)
	csrf, _ := body["csrf_token"].(string)
	hdr := map[string]string{"X-CSRF-Token": csrf}

	// First enrollment accepts the empty object the console posts.
	rec := h.do(http.MethodPost, "/api/v1/me/mfa/enroll", map[string]any{}, hdr, cookie)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("first enroll: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var en struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &en); err != nil || en.Secret == "" {
		t.Fatalf("enroll body: %s", rec.Body.String())
	}
	first := en.Secret

	rec = h.do(http.MethodPost, "/api/v1/me/mfa/confirm", map[string]any{"code": "000000"}, hdr, cookie)
	if rec.Result().StatusCode < 400 {
		t.Fatalf("bogus code accepted: %d", rec.Result().StatusCode)
	}
	rec = h.do(http.MethodPost, "/api/v1/me/mfa/confirm", map[string]any{"code": totpFor(t, first)}, hdr, cookie)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// The factor is live: login now demands a code, and only the right one.
	rec = h.do(http.MethodPost, "/api/v1/auth/login", map[string]any{"email": email, "password": password, "tenant": slug}, nil)
	if rec.Result().StatusCode != http.StatusUnauthorized {
		t.Fatalf("login without code: %d", rec.Result().StatusCode)
	}
	rec = h.do(http.MethodPost, "/api/v1/auth/login", map[string]any{"email": email, "password": password, "tenant": slug, "code": totpFor(t, first)}, nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("login with code: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// Rotation over an active factor: proof required, password satisfies it.
	rec = h.do(http.MethodPost, "/api/v1/me/mfa/enroll", map[string]any{}, hdr, cookie)
	if rec.Result().StatusCode < 400 {
		t.Fatalf("re-enroll without proof: %d", rec.Result().StatusCode)
	}
	rec = h.do(http.MethodPost, "/api/v1/me/mfa/enroll", map[string]any{"password": password}, hdr, cookie)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("re-enroll with password proof: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &en); err != nil || en.Secret == "" || en.Secret == first {
		t.Fatalf("rotation must yield a fresh secret: %s", rec.Body.String())
	}
	second := en.Secret

	// The old factor keeps working until the replacement is confirmed with
	// its own code — the old code must not promote the pending secret.
	rec = h.do(http.MethodPost, "/api/v1/me/mfa/confirm", map[string]any{"code": totpFor(t, first)}, hdr, cookie)
	if rec.Result().StatusCode < 400 {
		t.Fatalf("old code confirmed the replacement: %d", rec.Result().StatusCode)
	}
	rec = h.do(http.MethodPost, "/api/v1/me/mfa/confirm", map[string]any{"code": totpFor(t, second)}, hdr, cookie)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("confirm replacement: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	rec = h.do(http.MethodPost, "/api/v1/auth/login", map[string]any{"email": email, "password": password, "tenant": slug, "code": totpFor(t, second, 1)}, nil)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("login after rotation: %d", rec.Result().StatusCode)
	}
	rec = h.do(http.MethodPost, "/api/v1/auth/login", map[string]any{"email": email, "password": password, "tenant": slug, "code": totpFor(t, first, 1)}, nil)
	if rec.Result().StatusCode != http.StatusUnauthorized {
		t.Fatalf("retired factor still authenticates: %d", rec.Result().StatusCode)
	}
}

func TestMFAEndpointsHonestWhenFlagOff(t *testing.T) {
	h := newAuthHarness(t)
	h.cfg.Flags.MFA = false
	slug, email, password := h.makeTenantUser("agent")
	resp, body := h.login(slug, email, password)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status %d", resp.StatusCode)
	}
	cookie := sessionCookie(resp)
	csrf, _ := body["csrf_token"].(string)
	rec := h.do(http.MethodPost, "/api/v1/me/mfa/enroll", map[string]any{}, map[string]string{"X-CSRF-Token": csrf}, cookie)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("enroll with flag off: %d, want honest 404", rec.Result().StatusCode)
	}
}
