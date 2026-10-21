package httpapi

import (
	"net/http"
	"strings"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// handleProtectedResource advertises the MCP authorization server metadata (RFC 9728).
func (s *Server) handleProtectedResource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.Cfg.PublicURL + "/mcp",
		"resource_name":            "quikticket",
		"resource_documentation":   s.Cfg.PublicURL + "/docs/MCP.md",
		"authorization_servers":    []string{s.Cfg.PublicURL},
		"bearer_methods_supported": []string{"header"},
		// quikticket scopes *are* permission strings (tickets:read, kb:publish,
		// ...) — the same vocabulary that narrows a REST token narrows MCP tools.
		"scopes_supported": authz.All(),
	})
}

// handleIntrospect is an RFC 7662-style introspection endpoint for quikticket
// API tokens (which are also MCP bearer credentials). A caller may introspect
// their own token always; introspecting someone else's token within the tenant
// requires token:manage. Tokens from other tenants answer `active: false` —
// the same answer as a revoked one, so the endpoint cannot be used to probe
// whether a token exists anywhere else.
func (s *Server) handleIntrospect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Token) == "" {
		writeProblem(w, r, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	caller, ok := tenant.FromContext(r.Context())
	if !ok {
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
		return
	}
	actor, hit, err := s.Auth.ActorFromToken(r.Context(), in.Token)
	if err != nil || actor.TenantID == "" || actor.TenantID != caller.TenantID {
		writeJSON(w, http.StatusOK, map[string]any{"active": false})
		return
	}
	if actor.UserID != caller.UserID && !authz.Can(r.Context(), authz.TokenManage) {
		writeProblem(w, r, http.StatusForbidden, "not_your_token",
			"introspecting another user's token needs token:manage")
		return
	}
	out := map[string]any{
		"active":     true,
		"token_type": "Bearer",
		"sub":        actor.UserID,
		"username":   actor.Email,
		"client_id":  hit.Token.ID,
		"tenant":     actor.Tenant,
		"iat":        hit.Token.CreatedAt.Unix(),
		"scope":      strings.Join(hit.Token.Scopes, " "),
		"token_name": hit.Token.Name,
	}
	if hit.Token.ExpiresAt != nil {
		out["exp"] = hit.Token.ExpiresAt.Unix()
	}
	writeJSON(w, http.StatusOK, out)
}
