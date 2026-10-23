package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestOIDCStartRefusesUntilConfigured(t *testing.T) {
	s := &Server{Cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	s.handleOIDCStart(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/start", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("flag off: status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "oidc is not configured") {
		t.Fatalf("body %s", rec.Body.String())
	}

	s.Cfg.Flags.OIDC = true
	rec = httptest.NewRecorder()
	s.handleOIDCStart(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/start", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty client: status %d", rec.Code)
	}
}

func TestOIDCVerifiedEmailRequiresExplicitTrue(t *testing.T) {
	yes := true
	no := false
	if email, err := oidcVerifiedEmail("ada@example.test", &yes); err != nil || email != "ada@example.test" {
		t.Fatalf("verified: %q %v", email, err)
	}
	if _, err := oidcVerifiedEmail("ada@example.test", nil); err == nil {
		t.Fatal("missing email_verified was accepted")
	}
	if _, err := oidcVerifiedEmail("ada@example.test", &no); err == nil {
		t.Fatal("email_verified false was accepted")
	}
	if _, err := oidcVerifiedEmail("  ", &yes); err == nil {
		t.Fatal("blank email was accepted")
	}
}

func TestOIDCIssuerRequiresHTTPSInProduction(t *testing.T) {
	s := &Server{Cfg: &config.Config{Env: "production"}}
	s.Cfg.OIDC.Issuer = "http://idp.example"
	if _, err := s.oidcDiscover(context.Background()); err == nil {
		t.Fatal("production accepted an http issuer")
	}
	s.Cfg.Env = "prod"
	if _, err := s.oidcDiscover(context.Background()); err == nil {
		t.Fatal("prod accepted an http issuer")
	}
}

func TestAvatarServeTenantScopedNosniffAndNoTraversal(t *testing.T) {
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{}}
	s.Cfg.Storage.Dir = dir
	s.Cfg.Flags.Avatars = true

	// Minimal 1x1 PNG header + bytes so DetectContentType identifies image/png.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "avatar.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(pngBytes); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	tenantA := authContext{
		Actor:  tenant.Actor{UserID: "user-a", TenantID: "tenant-a"},
		Method: "session",
	}
	tenantB := authContext{
		Actor:  tenant.Actor{UserID: "user-b", TenantID: "tenant-b"},
		Method: "session",
	}

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/me/avatar", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq = upReq.WithContext(withAuth(upReq.Context(), tenantA))
	upRec := httptest.NewRecorder()
	s.handleAvatarUpload(upRec, upReq)
	if upRec.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", upRec.Code, upRec.Body.String())
	}
	var upOut struct {
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.Unmarshal(upRec.Body.Bytes(), &upOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(upOut.AvatarURL, "/avatars/") {
		t.Fatalf("avatar_url = %q, want /avatars/* prefix", upOut.AvatarURL)
	}

	// Same tenant can fetch the avatar with nosniff.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1"+upOut.AvatarURL, nil)
	getReq = getReq.WithContext(withAuth(getReq.Context(), tenantA))
	getRec := httptest.NewRecorder()
	s.handleAvatar(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("same-tenant get status = %d, body = %s", getRec.Code, getRec.Body.String())
	}
	if got := getRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := getRec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", got)
	}
	if !bytes.Equal(getRec.Body.Bytes(), pngBytes) {
		t.Fatalf("body mismatch")
	}

	// Other tenant cannot fetch tenant-a's avatar.
	crossReq := httptest.NewRequest(http.MethodGet, "/api/v1"+upOut.AvatarURL, nil)
	crossReq = crossReq.WithContext(withAuth(crossReq.Context(), tenantB))
	crossRec := httptest.NewRecorder()
	s.handleAvatar(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant status = %d, want 404", crossRec.Code)
	}

	// Path traversal attempts are rejected.
	if err := os.WriteFile(filepath.Join(dir, "secret.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"/api/v1/avatars/../secret.png",
		"/api/v1/avatars/..%2fsecret.png",
		"/api/v1/avatars/%2e%2e/secret.png",
		"/api/v1/avatars/..",
	} {
		trReq := httptest.NewRequest(http.MethodGet, target, nil)
		trReq = trReq.WithContext(withAuth(trReq.Context(), tenantA))
		trRec := httptest.NewRecorder()
		s.handleAvatar(trRec, trReq)
		if trRec.Code != http.StatusNotFound {
			t.Fatalf("traversal %q status = %d, want 404", target, trRec.Code)
		}
	}
}

func TestHumanBaseURLPrefersNotifyBaseURL(t *testing.T) {
	s := &Server{
		Cfg: &config.Config{
			PublicURL: "http://localhost:8080",
		},
	}
	s.Cfg.Notify.BaseURL = "http://localhost:3000/"
	if got := s.humanBaseURL(); got != "http://localhost:3000" {
		t.Fatalf("humanBaseURL with Notify.BaseURL = %q, want http://localhost:3000", got)
	}
	s.Cfg.Notify.BaseURL = "  "
	if got := s.humanBaseURL(); got != "http://localhost:8080" {
		t.Fatalf("humanBaseURL fallback = %q, want http://localhost:8080", got)
	}
}
