package httpapi

// mount from router: s.mountProfile(api)
//
// Call it on the /api/v1 router (the one that already runs Authenticate), not
// inside the RequireAuth group. Password reset and OIDC are public; this
// method applies RequireAuth and CSRF to the signed-in routes itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/storage"
)

const (
	maxAvatarBytes     = 2 << 20
	oidcStateCookie    = "qt_oidc_state"
	oidcVerifierCookie = "qt_oidc_verifier"
)

// mountProfile registers the profile, password, session, and flag-gated
// identity routes. See the file comment for where to call it.
func (s *Server) mountProfile(r chi.Router) {
	r.Post("/auth/password/reset/request", s.handlePasswordResetRequest)
	r.Post("/auth/password/reset/confirm", s.handlePasswordResetConfirm)
	r.Get("/auth/oidc/start", s.handleOIDCStart)
	r.Get("/auth/oidc/callback", s.handleOIDCCallback)

	r.Group(func(auth chi.Router) {
		auth.Use(s.RequireAuth)
		auth.Use(s.CSRF)
		auth.Patch("/me/profile", s.handleUpdateProfile)
		auth.Post("/me/password", s.handleChangePassword)
		auth.Get("/me/sessions", s.handleListSessions)
		auth.Delete("/me/sessions/{id}", s.handleRevokeMySession)
		auth.Post("/me/mfa/enroll", s.handleMFAEnroll)
		auth.Post("/me/mfa/confirm", s.handleMFAConfirm)
		auth.Post("/me/avatar", s.handleAvatarUpload)
		auth.Get("/avatars/{file}", s.handleAvatar)
	})
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	a, _ := authFrom(r.Context())
	var in struct {
		DisplayName string `json:"display_name"`
		Title       string `json:"title"`
		Phone       string `json:"phone"`
		Locale      string `json:"locale"`
		Timezone    string `json:"timezone"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {display_name, title, phone, locale, timezone}")
		return
	}
	user, err := s.Auth.UpdateProfile(r.Context(), a.Actor.UserID, authn.ProfileInput{
		DisplayName: in.DisplayName, Title: in.Title, Phone: in.Phone, Locale: in.Locale, Timezone: in.Timezone,
	})
	if err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, profileJSON(user))
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	a, _ := authFrom(r.Context())
	var in struct {
		Current string `json:"current_password"`
		Next    string `json:"new_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {current_password, new_password}")
		return
	}
	if err := s.Auth.ChangePassword(r.Context(), a.Actor.UserID, in.Current, in.Next, a.Session); err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	a, _ := authFrom(r.Context())
	rows, err := s.Auth.ListSessions(r.Context(), a.Actor.UserID, a.Session)
	if err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	if rows == nil {
		rows = []authn.SessionView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": rows})
}

func (s *Server) handleRevokeMySession(w http.ResponseWriter, r *http.Request) {
	a, _ := authFrom(r.Context())
	if err := s.Auth.RevokeOtherSession(r.Context(), a.Actor.UserID, a.Session, chi.URLParam(r, "id")); err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePasswordResetRequest(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.PasswordReset {
		writeProblem(w, r, http.StatusNotFound, "not_found", "password reset is disabled")
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {email}")
		return
	}
	ctx := authn.WithRequestID(r.Context(), RequestIDFrom(r.Context()))
	if err := s.Auth.RequestPasswordReset(ctx, in.Email); err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePasswordResetConfirm(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.PasswordReset {
		writeProblem(w, r, http.StatusNotFound, "not_found", "password reset is disabled")
		return
	}
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {token, password}")
		return
	}
	if err := s.Auth.ConfirmPasswordReset(r.Context(), in.Token, in.Password); err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) oidcReady() bool {
	return s.Cfg != nil && s.Cfg.Flags.OIDC &&
		strings.TrimSpace(s.Cfg.OIDC.Issuer) != "" &&
		strings.TrimSpace(s.Cfg.OIDC.ClientID) != ""
}

func (s *Server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	if !s.oidcReady() {
		writeProblem(w, r, http.StatusNotFound, "not_found", "oidc is not configured")
		return
	}
	disc, err := s.oidcDiscover(r.Context())
	if err != nil {
		s.Logger.Warn("oidc discovery", "err", err)
		writeProblem(w, r, http.StatusBadGateway, "oidc_discovery", "could not read the identity provider")
		return
	}
	state, err := authn.NewToken(24)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	verifier, challenge, err := authn.NewPKCE()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setOIDCCookie(w, oidcStateCookie, state)
	s.setOIDCCookie(w, oidcVerifierCookie, verifier)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", s.Cfg.OIDC.ClientID)
	q.Set("redirect_uri", s.oidcRedirectURI())
	q.Set("scope", "openid email profile")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	http.Redirect(w, r, disc.AuthorizationEndpoint+"?"+q.Encode(), http.StatusFound)
}

func (s *Server) setOIDCCookie(w http.ResponseWriter, name, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Domain:   s.Cfg.Security.CookieDomain,
		MaxAge:   600,
		Secure:   s.Cfg.Security.CookieSecure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearOIDCCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: "/", Domain: s.Cfg.Security.CookieDomain,
		MaxAge: -1, Secure: s.Cfg.Security.CookieSecure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !s.oidcReady() {
		writeProblem(w, r, http.StatusNotFound, "not_found", "oidc is not configured")
		return
	}
	cookie, err := r.Cookie(oidcStateCookie)
	verifierCookie, verifierErr := r.Cookie(oidcVerifierCookie)
	s.clearOIDCCookie(w, oidcStateCookie)
	s.clearOIDCCookie(w, oidcVerifierCookie)
	if err != nil || cookie.Value == "" || !authn.ConstantTimeEqual(cookie.Value, r.URL.Query().Get("state")) {
		writeProblem(w, r, http.StatusBadRequest, "oidc_state", "sign-in state did not match; start again")
		return
	}
	if verifierErr != nil || strings.TrimSpace(verifierCookie.Value) == "" {
		writeProblem(w, r, http.StatusBadRequest, "oidc_pkce", "sign-in could not be verified; start again")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		writeProblem(w, r, http.StatusBadRequest, "oidc_code", "the identity provider did not return a code")
		return
	}
	email, err := s.oidcEmail(r.Context(), code, verifierCookie.Value)
	if err != nil {
		// Do not log the authorization code, state, or tokens. The error text
		// from this path is a fixed sentence, not the provider payload.
		s.Logger.Warn("oidc callback", "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusBadGateway, "oidc_token", "could not complete sign-in with the identity provider")
		return
	}
	res, err := s.Auth.SessionForEmail(r.Context(), email)
	if err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	s.SetSessionCookies(w, res.SessionToken, res.CSRFToken, res.ExpiresAt)
	http.Redirect(w, r, s.humanBaseURL()+"/", http.StatusFound)
}

func (s *Server) humanBaseURL() string {
	if s.Cfg == nil {
		return ""
	}
	base := strings.TrimSpace(s.Cfg.Notify.BaseURL)
	if base == "" {
		base = s.Cfg.PublicURL
	}
	return strings.TrimRight(base, "/")
}

func (s *Server) oidcRedirectURI() string {
	if u := strings.TrimSpace(s.Cfg.OIDC.RedirectURL); u != "" {
		return u
	}
	return strings.TrimRight(s.Cfg.PublicURL, "/") + "/api/v1/auth/oidc/callback"
}

type oidcEndpoints struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
}

func (s *Server) oidcDiscover(ctx context.Context) (oidcEndpoints, error) {
	issuer := strings.TrimRight(strings.TrimSpace(s.Cfg.OIDC.Issuer), "/")
	var zero oidcEndpoints
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return zero, errors.New("oidc issuer must be an http(s) URL")
	}
	if s.Cfg.IsProduction() && u.Scheme != "https" {
		return zero, errors.New("oidc issuer must be https in production")
	}
	var disc oidcEndpoints
	if err := s.oidcGetJSON(ctx, issuer+"/.well-known/openid-configuration", "", &disc); err != nil {
		return zero, err
	}
	if disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" || disc.UserinfoEndpoint == "" {
		return zero, errors.New("oidc discovery is missing an endpoint")
	}
	return disc, nil
}

func (s *Server) oidcEmail(ctx context.Context, code, verifier string) (string, error) {
	disc, err := s.oidcDiscover(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", s.oidcRedirectURI())
	form.Set("client_id", s.Cfg.OIDC.ClientID)
	form.Set("code_verifier", verifier)
	if secret := s.Cfg.OIDC.ClientSecret; secret != "" {
		form.Set("client_secret", secret)
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if err := s.oidcPostForm(ctx, disc.TokenEndpoint, form, &token); err != nil {
		return "", err
	}
	if token.AccessToken == "" {
		return "", errors.New("oidc token response had no access_token")
	}
	var info struct {
		Email         string `json:"email"`
		EmailVerified *bool  `json:"email_verified"`
	}
	if err := s.oidcGetJSON(ctx, disc.UserinfoEndpoint, token.AccessToken, &info); err != nil {
		return "", err
	}
	return oidcVerifiedEmail(info.Email, info.EmailVerified)
}

// oidcVerifiedEmail requires the email_verified claim to be present and exactly true.
func oidcVerifiedEmail(email string, verified *bool) (string, error) {
	if verified == nil || !*verified {
		return "", errors.New("oidc email is not verified")
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return "", errors.New("oidc userinfo had no email")
	}
	return email, nil
}

func (s *Server) oidcGetJSON(ctx context.Context, endpoint, bearer string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return s.oidcDo(req, dest)
}

func (s *Server) oidcPostForm(ctx context.Context, endpoint string, form url.Values, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return s.oidcDo(req, dest)
}

func (s *Server) oidcDo(req *http.Request, dest any) error {
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errors.New("oidc provider returned " + res.Status)
	}
	return json.Unmarshal(body, dest)
}

func (s *Server) handleMFAEnroll(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.MFA {
		writeProblem(w, r, http.StatusNotFound, "not_found", "mfa is disabled")
		return
	}
	a, _ := authFrom(r.Context())
	// Replacing a confirmed factor needs proof — the current password or a
	// live code — and EnrollMFA only accepts that proof through the handler.
	// Without this body the rotation path in the service is unreachable and
	// a lost authenticator is a permanent lockout. A first enrollment sends
	// no body (or an empty one), which must keep working.
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {password} or {code}")
			return
		}
	}
	var proof []string
	if in.Password != "" {
		proof = append(proof, in.Password)
	}
	if in.Code != "" {
		proof = append(proof, in.Code)
	}
	secret, uri, err := s.Auth.EnrollMFA(r.Context(), a.Actor.UserID, a.Actor.Email, proof...)
	if err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "otpauth_url": uri, "enabled": false})
}

func (s *Server) handleMFAConfirm(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.MFA {
		writeProblem(w, r, http.StatusNotFound, "not_found", "mfa is disabled")
		return
	}
	a, _ := authFrom(r.Context())
	var in struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {code}")
		return
	}
	if err := s.Auth.ConfirmMFA(r.Context(), a.Actor.UserID, in.Code); err != nil {
		s.writeProfileErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true})
}

func (s *Server) handleAvatarUpload(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.Avatars {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatars are disabled")
		return
	}
	a, ok := authFrom(r.Context())
	if !ok || a.Actor.TenantID == "" {
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	if err := storage.ValidateKey(a.Actor.TenantID); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_tenant", "invalid tenant")
		return
	}
	if err := r.ParseMultipartForm(maxAvatarBytes); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_upload", "expected a multipart image")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_upload", `expected a form field named "file"`)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAvatarBytes+1))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(data) == 0 || len(data) > maxAvatarBytes {
		writeProblem(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "avatar must be a non-empty image under 2MB")
		return
	}
	ext, ok := avatarExt(data)
	if !ok {
		writeProblem(w, r, http.StatusBadRequest, "invalid_upload", "avatar must be a png, jpeg, gif, or webp")
		return
	}
	name, err := authn.NewToken(16)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	filename := name + ext
	store, err := s.avatarStore()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if _, err := store.Put(r.Context(), avatarTenantKey(a.Actor.TenantID, filename), bytes.NewReader(data)); err != nil {
		s.serverError(w, r, err)
		return
	}
	avatarURL := "/avatars/" + filename
	if s.Auth != nil {
		if err := s.Auth.SetAvatarURL(r.Context(), a.Actor.UserID, avatarURL); err != nil {
			s.writeProfileErr(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"avatar_url": avatarURL})
}

func (s *Server) handleAvatar(w http.ResponseWriter, r *http.Request) {
	if s.Cfg == nil || !s.Cfg.Flags.Avatars {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatars are disabled")
		return
	}
	a, ok := authFrom(r.Context())
	if !ok || a.Actor.TenantID == "" {
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	if err := storage.ValidateKey(a.Actor.TenantID); err != nil {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatar not found")
		return
	}
	if hasAvatarTraversal(r) {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatar not found")
		return
	}
	file := chi.URLParam(r, "file")
	if file == "" {
		file = strings.TrimPrefix(r.URL.Path, "/api/v1/avatars/")
	}
	if !validAvatarFile(file) {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatar not found")
		return
	}
	store, err := s.avatarStore()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rc, err := store.Open(r.Context(), avatarTenantKey(a.Actor.TenantID, file))
	if errors.Is(err, storage.ErrMissing) && s.avatarOwnedByTenant(r.Context(), a.Actor.TenantID, "/avatars/"+file) {
		rc, err = store.Open(r.Context(), "avatars/"+file)
	}
	if errors.Is(err, storage.ErrMissing) {
		writeProblem(w, r, http.StatusNotFound, "not_found", "avatar not found")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxAvatarBytes+1))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", avatarContentType(data, file))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func avatarTenantKey(tenantID, file string) string {
	return "avatars/" + tenantID + "/" + file
}

// avatarStore uses the configured driver. Avatars used to open a local disk
// even when attachments were on S3, so a production upload wrote a URL the
// reader could not open. An empty driver with a directory set keeps the old
// local-only behavior used by tests and dev configs that never set the driver.
func (s *Server) avatarStore() (storage.Driver, error) {
	if s == nil || s.Cfg == nil {
		return nil, errors.New("avatar storage: nil config")
	}
	d, err := storage.Open(s.Cfg)
	if err != nil {
		return nil, err
	}
	if d != nil {
		return d, nil
	}
	if dir := strings.TrimSpace(s.Cfg.Storage.Dir); dir != "" {
		return storage.NewLocal(dir)
	}
	return nil, errors.New("avatar storage is not configured")
}

func hasAvatarTraversal(r *http.Request) bool {
	for _, raw := range []string{r.URL.RawPath, r.URL.Path, r.RequestURI} {
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "..") ||
			strings.Contains(lower, "%2e") ||
			strings.Contains(lower, "%2f") ||
			strings.Contains(lower, "%5c") ||
			strings.Contains(lower, `\`) {
			return true
		}
	}
	return false
}

func validAvatarFile(file string) bool {
	if file == "" || file == "." || file == ".." || strings.HasPrefix(file, ".") {
		return false
	}
	if strings.Contains(file, "..") || strings.ContainsAny(file, `/\`) {
		return false
	}
	if path.Base(file) != file || filepath.Base(file) != file {
		return false
	}
	if err := storage.ValidateKey(file); err != nil {
		return false
	}
	ext := strings.ToLower(path.Ext(file))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return len(file) > len(ext)
	default:
		return false
	}
}

func avatarContentType(data []byte, file string) string {
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	switch ct := http.DetectContentType(data); ct {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return ct
	}
	switch strings.ToLower(path.Ext(file)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

func (s *Server) avatarOwnedByTenant(ctx context.Context, tenantID, avatarURL string) bool {
	if s.Pool == nil || tenantID == "" || avatarURL == "" {
		return false
	}
	exists, err := repo.NewIdentity(s.Pool).AvatarOwnedByTenant(ctx, tenantID, avatarURL)
	return err == nil && exists
}

func avatarExt(data []byte) (string, bool) {
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return ".webp", true
	}
	switch http.DetectContentType(data) {
	case "image/jpeg":
		return ".jpg", true
	case "image/png":
		return ".png", true
	case "image/gif":
		return ".gif", true
	case "image/webp":
		return ".webp", true
	default:
		return "", false
	}
}

func profileJSON(u repo.User) map[string]any {
	return map[string]any{
		"email":        u.Email,
		"display_name": u.DisplayName,
		"title":        u.Title,
		"phone":        u.Phone,
		"locale":       u.Locale,
		"timezone":     u.Timezone,
		"avatar_url":   u.AvatarURL,
	}
}

func (s *Server) writeProfileErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, authn.ErrFeatureDisabled):
		writeProblem(w, r, http.StatusNotFound, "not_found", "feature disabled")
	case errors.Is(err, authn.ErrPasswordMismatch):
		writeProblem(w, r, http.StatusBadRequest, "password_mismatch", "current password is incorrect")
	case errors.Is(err, authn.ErrPasswordTooShort):
		writeProblem(w, r, http.StatusBadRequest, "password_too_short", err.Error())
	case errors.Is(err, authn.ErrDisplayNameRequired), errors.Is(err, authn.ErrProfileField):
		writeProblem(w, r, http.StatusBadRequest, "invalid_profile", err.Error())
	case errors.Is(err, authn.ErrCurrentSession):
		writeProblem(w, r, http.StatusBadRequest, "current_session", "cannot revoke the current session")
	case errors.Is(err, authn.ErrSessionNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", "session not found")
	case errors.Is(err, authn.ErrResetToken):
		writeProblem(w, r, http.StatusBadRequest, "invalid_token", "reset token is invalid or expired")
	case errors.Is(err, authn.ErrMFACode):
		writeProblem(w, r, http.StatusBadRequest, "mfa_code", "authenticator code did not match")
	case errors.Is(err, authn.ErrInvalidCredentials):
		writeProblem(w, r, http.StatusUnauthorized, "invalid_credentials", "no account for that identity")
	case errors.Is(err, authn.ErrUserDisabled):
		writeProblem(w, r, http.StatusForbidden, "user_disabled", "user account is disabled")
	case errors.Is(err, authn.ErrTenantRequired):
		writeProblem(w, r, http.StatusConflict, "tenant_required", err.Error())
	case errors.Is(err, repo.ErrNoMembership):
		writeProblem(w, r, http.StatusForbidden, "no_membership", "user is not an active member of a workspace")
	default:
		s.serverError(w, r, err)
	}
}
