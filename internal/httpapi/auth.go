package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// authContext carries what the middleware resolved for this request.
type authContext struct {
	Actor   tenant.Actor
	Grant   authz.Grant
	Session string // session id, when cookie auth
	TokenID string // api token id, when bearer auth
	Method  string // "session" | "token" | ""
}

type authKey struct{}

func withAuth(ctx context.Context, a authContext) context.Context {
	return context.WithValue(ctx, authKey{}, a)
}

func authFrom(ctx context.Context) (authContext, bool) {
	a, ok := ctx.Value(authKey{}).(authContext)
	return a, ok && a.Method != ""
}

// Authenticate resolves credentials when present. It never rejects: endpoints decide
// whether an identity is required, so public routes stay public.
func (s *Server) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var (
			resolved authContext
			reason   string
		)

		switch {
		case s.authByBearer(r, &resolved, &reason):
		case s.authByCookie(r, &resolved, &reason):
		}

		if resolved.Method != "" {
			// Cache the resolved identity + grant once so handlers, services and authz
			// all read the same answer.
			ctx := withAuth(r.Context(), resolved)
			ctx = authz.WithGrant(ctx, resolved.Grant)
			ctx = tenant.WithActor(ctx, resolved.Actor)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		if reason != "" && strings.HasPrefix(r.URL.Path, "/api/") {
			// A credential was supplied but is not valid: say so instead of silently
			// treating the caller as anonymous, which invites silent permission bugs.
			switch reason {
			case "revoked":
				writeProblem(w, r, http.StatusUnauthorized, "token_revoked", "api token revoked or expired")
			case "disabled":
				writeProblem(w, r, http.StatusForbidden, "user_disabled", "user account is disabled")
			case "no_membership":
				writeProblem(w, r, http.StatusForbidden, "no_membership", "user is not an active member of that tenant")
			case "lookup_failed":
				// The credential may be perfectly fine; the identity store just
				// could not answer (pool exhaustion, DB down). Telling such a
				// caller to "sign in again" is a lie that also hides the real
				// incident from operators — a pool-starved deployment answered
				// 12k+ fake-401s in one measured window. Say unavailable.
				w.Header().Set("Retry-After", "5")
				writeProblem(w, r, http.StatusServiceUnavailable, "auth_unavailable", "identity lookup temporarily unavailable")
			default:
				writeProblem(w, r, http.StatusUnauthorized, "invalid_session", "session expired, sign in again")
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authByBearer(r *http.Request, out *authContext, reason *string) bool {
	header := r.Header.Get("Authorization")
	if header == "" {
		return false
	}
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		*reason = "malformed_bearer"
		return false
	}
	actor, hit, err := s.Auth.ActorFromToken(r.Context(), parts[1])
	switch {
	case errors.Is(err, repo.ErrTokenRevoked):
		*reason = "revoked"
		return false
	case errors.Is(err, repo.ErrNoMembership):
		*reason = "no_membership"
		return false
	case errors.Is(err, authn.ErrInvalidToken):
		*reason = "revoked"
		return false
	case err != nil:
		s.Logger.Warn("token lookup failed", "err", err)
		*reason = "lookup_failed"
		return false
	}
	custom, err := s.customRolePermissions(r.Context(), actor)
	if err != nil {
		*reason = "lookup_failed"
		return false
	}
	out.Actor = actor
	out.Grant = authz.GrantFor(actor, custom)
	out.TokenID = hit.Token.ID
	out.Method = "token"
	s.Auth.TouchCredential(r.Context(), "", hit.Token.ID)
	return true
}

func (s *Server) authByCookie(r *http.Request, out *authContext, reason *string) bool {
	c, err := r.Cookie(authn.SessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	actor, sessionID, err := s.Auth.ActorFromSession(r.Context(), c.Value)
	switch {
	case errors.Is(err, repo.ErrSessionExpired):
		*reason = "expired"
		return false
	case errors.Is(err, authn.ErrUserDisabled):
		*reason = "disabled"
		return false
	case errors.Is(err, repo.ErrNoMembership):
		*reason = "no_membership"
		return false
	case err != nil:
		s.Logger.Warn("session lookup failed", "err", err)
		*reason = "lookup_failed"
		return false
	}
	custom, err := s.customRolePermissions(r.Context(), actor)
	if err != nil {
		*reason = "lookup_failed"
		return false
	}
	out.Actor = actor
	out.Grant = authz.GrantFor(actor, custom)
	out.Session = sessionID
	out.Method = "session"
	s.Auth.TouchCredential(r.Context(), sessionID, "")
	return true
}

// customRolePermissions loads a custom role's permission list, if the tenant replaced
// the built-in defaults for this role name. A missing row is not an error (the built-in
// defaults apply), but any other query failure fails closed: falling back to defaults
// could grant more than the tenant's customised role allows, so the caller gets 503
// auth_unavailable instead.
func (s *Server) customRolePermissions(ctx context.Context, actor tenant.Actor) ([]string, error) {
	perms, err := repo.NewIdentity(s.Pool).RolePermissions(ctx, actor.TenantID, actor.Role)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.Logger.Error("role permissions lookup failed", "err", err, "role", actor.Role)
		return nil, err
	}
	return perms, nil
}

// RequireAuth rejects anonymous callers.
func (s *Server) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authFrom(r.Context()); !ok {
			// RFC 9728: a 401 from a protected resource points the client at
			// the authorization metadata so MCP clients can bootstrap sign-in.
			w.Header().Set("WWW-Authenticate",
				`Bearer resource_metadata="`+s.Cfg.PublicURL+`/.well-known/oauth-protected-resource"`)
			writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in or provide an api token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequirePerm rejects callers whose grant lacks perm. Handlers that need finer rules
// (own record only, approval step only) call authz.Require inside the service layer.
func (s *Server) RequirePerm(perm string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a, ok := authFrom(r.Context())
			if !ok {
				writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in or provide an api token")
				return
			}
			if !a.Grant.Allows(perm) {
				writeProblem(w, r, http.StatusForbidden, "permission_denied", "requires "+perm)
				return
			}
			next(w, r)
		}
	}
}

// CSRF guards cookie-authenticated writes. Bearer tokens are not browser-readable, so
// they are exempt. The token is compared against the hash stored with the session.
func (s *Server) CSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := authFrom(r.Context())
		if !ok || a.Method != "session" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get(authn.CSRFHeaderName)
		if got == "" {
			got = r.FormValue("_csrf")
		}
		if got == "" {
			writeProblem(w, r, http.StatusForbidden, "csrf_missing", "missing "+authn.CSRFHeaderName+" header")
			return
		}
		want, err := s.Auth.SessionCSRFHash(r.Context(), s.sessionToken(r))
		if err != nil {
			writeProblem(w, r, http.StatusUnauthorized, "invalid_session", "session expired, sign in again")
			return
		}
		if !authn.ConstantTimeEqual(authn.HashToken(got), want) {
			writeProblem(w, r, http.StatusForbidden, "csrf_mismatch", "csrf token does not match this session")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) sessionToken(r *http.Request) string {
	if c, err := r.Cookie(authn.SessionCookieName); err == nil {
		return c.Value
	}
	return ""
}

// SetSessionCookies installs the session and CSRF cookies after a successful login.
func (s *Server) SetSessionCookies(w http.ResponseWriter, sessionToken, csrfToken string, expires time.Time) {
	secure := s.Cfg.Security.CookieSecure
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure follows config; HttpOnly and SameSite are set
		Name:     authn.SessionCookieName,
		Value:    sessionToken,
		Path:     "/",
		Domain:   s.Cfg.Security.CookieDomain,
		Expires:  expires,
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- CSRF cookie is readable by JS; Secure follows config
		Name:     authn.CSRFCookieName,
		Value:    csrfToken,
		Path:     "/",
		Domain:   s.Cfg.Security.CookieDomain,
		Expires:  time.Now().Add(authn.CSRFLifetime),
		Secure:   secure,
		HttpOnly: false,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookies logs the browser out.
func (s *Server) ClearSessionCookies(w http.ResponseWriter) {
	secure := s.Cfg.Security.CookieSecure
	for _, name := range []string{authn.SessionCookieName, authn.CSRFCookieName} {
		http.SetCookie(w, &http.Cookie{ // #nosec G124 -- clears the session; Secure follows config
			Name:     name,
			Value:    "",
			Path:     "/",
			Domain:   s.Cfg.Security.CookieDomain,
			MaxAge:   -1,
			Expires:  time.Unix(1, 0),
			Secure:   secure,
			HttpOnly: name == authn.SessionCookieName,
			SameSite: http.SameSiteLaxMode,
		})
	}
}
