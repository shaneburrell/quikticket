package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// handleWhoami reports the caller identity and what it may do.
func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	a, ok := authFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": false,
			"via":           "anonymous",
			"note":          "no session or API token supplied",
		})
		return
	}
	body := map[string]any{
		"authenticated": true,
		"user_id":       a.Actor.UserID,
		"email":         a.Actor.Email,
		"name":          a.Actor.Name,
		"tenant":        a.Actor.Tenant,
		"tenant_id":     a.Actor.TenantID,
		"role":          a.Actor.Role,
		"via":           a.Actor.Via,
		// Report what the caller can actually do: role permissions narrowed by scopes.
		"permissions": a.Grant.Effective(),
		"scopes":      a.Actor.Scopes,
	}
	if u, err := repo.NewIdentity(s.Pool).UserByID(r.Context(), a.Actor.UserID); err == nil {
		body["title"] = u.Title
		body["phone"] = u.Phone
		body["locale"] = u.Locale
		body["timezone"] = u.Timezone
	}
	writeJSON(w, http.StatusOK, body)
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Tenant   string `json:"tenant,omitempty"`
	Code     string `json:"code,omitempty"`
}

// handleLogin exchanges credentials for a session cookie pair.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in loginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {email, password, tenant?}")
		return
	}
	ip, ua := clientInfo(r)

	res, err := s.Auth.Login(r.Context(), in.Email, in.Password, strings.ToLower(strings.TrimSpace(in.Tenant)), ip, ua, in.Code)
	switch {
	case errors.Is(err, authn.ErrMFARequired):
		writeProblem(w, r, http.StatusUnauthorized, "mfa_required", "authenticator code required")
		return
	case errors.Is(err, authn.ErrMFACode):
		writeProblem(w, r, http.StatusUnauthorized, "mfa_invalid", "authenticator code did not match")
		return
	case errors.Is(err, authn.ErrInvalidCredentials):
		// Identical response body for unknown user and wrong password.
		writeProblem(w, r, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	case err != nil:
		if strings.Contains(err.Error(), "try again after") {
			writeProblem(w, r, http.StatusTooManyRequests, "locked", err.Error())
			return
		}
		s.Logger.Error("login failed", "err", err, "email", in.Email)
		writeProblem(w, r, http.StatusInternalServerError, "login_error", "login failed")
		return
	}

	s.SetSessionCookies(w, res.SessionToken, res.CSRFToken, res.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"email":         res.Actor.Email,
		"name":          res.Actor.Name,
		"tenant":        res.Actor.Tenant,
		"role":          res.Actor.Role,
		"expires_at":    res.ExpiresAt.UTC().Format(time.RFC3339),
		"csrf_token":    res.CSRFToken,
	})
}

// handleLogout revokes the current session and clears cookies.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if a, ok := authFrom(r.Context()); ok && a.Session != "" {
		if err := s.Auth.Logout(r.Context(), a.Session, a.Actor.Email); err != nil {
			s.Logger.Warn("logout", "err", err)
		}
	}
	s.ClearSessionCookies(w)
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
}

// handlePermissions lists the permission catalogue (for the role editor UI).
func (s *Server) handlePermissions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"permissions": authz.All()})
}

// handleRoles lists roles for the caller's tenant with their effective permissions.
func (s *Server) handleRoles(w http.ResponseWriter, r *http.Request) {
	actor, _ := tenant.FromContext(r.Context())

	rows, err := repo.NewIdentity(s.Pool).ListRoles(r.Context(), actor.TenantID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	type roleView struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Builtin     bool     `json:"builtin"`
		Effective   []string `json:"effective_permissions"`
		Custom      []string `json:"custom_permissions"`
	}
	var out []roleView
	for _, rr := range rows {
		out = append(out, roleView{
			Name: rr.Name, Description: rr.Description, Builtin: rr.Builtin, Custom: rr.Permissions,
			Effective: authz.GrantFor(tenant.Actor{Role: rr.Name}, rr.Permissions).Permissions,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"roles": out})
}

type createTokenRequest struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	ExpiresIn string   `json:"expires_in,omitempty"`
}

// handleCreateToken mints an API token. The plaintext is returned exactly once.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := tenant.FromContext(r.Context())
	var in createTokenRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {name, scopes?, expires_in?}")
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeProblem(w, r, http.StatusBadRequest, "name_required", "token name is required")
		return
	}
	// Unknown scopes are dropped so a typo cannot silently widen authority.
	valid := authz.All()
	known := make(map[string]bool, len(valid))
	for _, p := range valid {
		known[p] = true
	}
	known[authz.SystemAll] = true
	var scopes []string
	for _, sc := range in.Scopes {
		if sc = strings.TrimSpace(sc); sc != "" {
			if !known[sc] {
				writeProblem(w, r, http.StatusBadRequest, "unknown_scope", "unknown scope: "+sc)
				return
			}
			scopes = append(scopes, sc)
		}
	}

	var expires *time.Time
	if in.ExpiresIn != "" {
		d, err := time.ParseDuration(in.ExpiresIn)
		if err != nil || d <= 0 {
			writeProblem(w, r, http.StatusBadRequest, "bad_expiry", "expires_in must be a positive duration like 720h")
			return
		}
		t := time.Now().UTC().Add(d)
		expires = &t
	}

	plaintext, id, err := s.Auth.MintToken(r.Context(), actor, in.Name, scopes, expires)
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			writeProblem(w, r, http.StatusConflict, "token_exists", err.Error())
			return
		}
		s.Logger.Error("mint token", "err", err)
		writeProblem(w, r, http.StatusInternalServerError, "token_error", "could not create token")
		return
	}
	if s.Audit != nil {
		if err := s.Audit.Log(r.Context(), "token.create", "token", id, in.Name,
			map[string]any{"name": in.Name, "scopes": scopes, "expires_at": expires}); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	// Shown once: store it now, quikticket cannot show it again.
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":           id,
		"name":         in.Name,
		"token":        plaintext,
		"scopes":       scopes,
		"expires_at":   expires,
		"reminder":     "copy this token now; it cannot be retrieved later",
		"mcp_endpoint": s.Cfg.PublicURL + "/mcp",
	})
}

// handleListTokens lists the tenant's API tokens without secrets.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	actor, _ := tenant.FromContext(r.Context())
	tokens, err := repo.NewIdentity(s.Pool).ListAPITokens(r.Context(), actor.TenantID)
	if err != nil {
		s.Logger.Error("list tokens failed", "err", err, "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusBadGateway, "db_error", "the database could not be queried")
		return
	}
	type view struct {
		ID         string     `json:"id"`
		Name       string     `json:"name"`
		Prefix     string     `json:"prefix"`
		Scopes     []string   `json:"scopes"`
		UserID     string     `json:"user_id"`
		LastUsedAt *time.Time `json:"last_used_at,omitempty"`
		ExpiresAt  *time.Time `json:"expires_at,omitempty"`
		CreatedAt  time.Time  `json:"created_at"`
	}
	out := make([]view, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, view{t.ID, t.Name, t.Prefix, t.Scopes, t.UserID, t.LastUsedAt, t.ExpiresAt, t.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

// handleRevokeToken revokes one token.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := tenant.FromContext(r.Context())
	id := chi.URLParam(r, "id")
	if id == "" {
		writeProblem(w, r, http.StatusBadRequest, "id_required", "token id is required")
		return
	}
	if err := s.Auth.RevokeToken(r.Context(), actor, id); err != nil {
		if errors.Is(err, repo.ErrTokenRevoked) {
			writeProblem(w, r, http.StatusNotFound, "token_not_found", "no active token with that id")
			return
		}
		s.Logger.Error("revoke token failed", "err", err, "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusBadGateway, "db_error", "the database could not be queried")
		return
	}
	if s.Audit != nil {
		if err := s.Audit.Log(r.Context(), "token.revoke", "token", id, "API token revoked", nil); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "id": id})
}

type inviteRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

// handleInvite creates (or replaces) an invitation. Delivery is a later concern; the
// link is returned so it can be pasted or emailed manually.
func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request) {
	a, ok := authFrom(r.Context())
	if !ok {
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in or provide an api token")
		return
	}
	actor := a.Actor
	var in inviteRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {email, role}")
		return
	}
	in.Email = authn.NormalizeEmail(in.Email)
	if !strings.Contains(in.Email, "@") {
		writeProblem(w, r, http.StatusBadRequest, "bad_email", "a valid email is required")
		return
	}
	if in.Role == "" {
		in.Role = tenant.RoleRequester
	}
	if !isKnownRole(in.Role) {
		writeProblem(w, r, http.StatusBadRequest, "bad_role", "unknown role: "+in.Role)
		return
	}
	// A manager holds user:invite but not admin's "*". Granting a role whose
	// permissions are not covered by the inviter would let them accept the
	// link themselves and escalate.
	if !authn.CanGrantRole(a.Grant, in.Role) {
		writeProblem(w, r, http.StatusForbidden, "role_not_grantable", "you cannot invite a role with permissions you do not hold")
		return
	}

	secret, err := authn.NewToken(32)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "token_error", "could not create invite")
		return
	}
	expires := time.Now().UTC().Add(7 * 24 * time.Hour)
	id, err := repo.NewIdentity(s.Pool).CreateInvite(r.Context(), actor.TenantID, in.Email, in.Role,
		authn.HashToken(secret), actor.UserID, expires)
	if err != nil {
		s.Logger.Error("create invite failed", "err", err, "request_id", RequestIDFrom(r.Context()))
		writeProblem(w, r, http.StatusBadGateway, "db_error", "the database could not be queried")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          id,
		"email":       in.Email,
		"role":        in.Role,
		"invite_link": "/accept-invite?token=" + secret,
		"token":       secret,
		"expires_at":  expires,
		"note":        "delivery by email lands with the notification engine (Day 4)",
	})
}

// handleAcceptInvite converts an invite token into an account and signs the user in.
func (s *Server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected {token, password}")
		return
	}
	sessionEmail := ""
	if a, ok := authFrom(r.Context()); ok {
		sessionEmail = a.Actor.Email
	}
	res, err := s.Auth.AcceptInvite(r.Context(), in.Token, in.Password, sessionEmail)
	if err != nil {
		switch {
		case errors.Is(err, repo.ErrTokenRevoked):
			writeProblem(w, r, http.StatusUnauthorized, "invite_invalid", "invite is invalid or expired")
		case errors.Is(err, authn.ErrInviteSigninRequired):
			writeProblem(w, r, http.StatusConflict, "invite_signin_required", err.Error())
		case errors.Is(err, authn.ErrInviteWrongUser):
			writeProblem(w, r, http.StatusForbidden, "invite_wrong_user", err.Error())
		case errors.Is(err, authn.ErrAlreadyMember):
			writeProblem(w, r, http.StatusConflict, "already_member", err.Error())
		case strings.Contains(err.Error(), "at least"):
			writeProblem(w, r, http.StatusBadRequest, "weak_password", err.Error())
		default:
			s.Logger.Error("accept invite", "err", err)
			writeProblem(w, r, http.StatusInternalServerError, "invite_error", "could not accept invite")
		}
		return
	}
	s.SetSessionCookies(w, res.SessionToken, res.CSRFToken, res.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"email":         res.Actor.Email,
		"tenant":        res.Actor.Tenant,
		"role":          res.Actor.Role,
		"csrf_token":    res.CSRFToken,
	})
}

func isKnownRole(role string) bool {
	for _, r := range authz.Roles() {
		if r == role {
			return true
		}
	}
	return false
}

func clientInfo(r *http.Request) (ip, userAgent string) {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host, r.UserAgent()
}
