// Package tenant carries the authenticated actor through the request context so every
// layer (services, repositories, MCP) sees the same identity and permissions.
package tenant

import "context"

// Role names known to the system. Custom roles resolve to the same permission set.
const (
	RoleAdmin     = "admin"
	RoleManager   = "manager"
	RoleAgent     = "agent"
	RoleRequester = "requester"
	RoleReadonly  = "readonly"
)

// Actor is "who is acting, in which tenant, with which role, over which channel".
type Actor struct {
	UserID   string
	Email    string
	Name     string
	TenantID string
	Tenant   string // slug
	Role     string
	Via      string // "session" | "token" | "mcp" | "system"
	TokenID  string
	Scopes   []string
}

// IsAdmin is a convenience for the handful of places that really do branch on admin.
func (a Actor) IsAdmin() bool { return a.Role == RoleAdmin }

type actorKey struct{}

// WithActor stores the actor in ctx.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// FromContext returns the actor, if any.
func FromContext(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok && a.UserID != ""
}

// System returns an actor used by CLI commands and background jobs that are trusted to
// act across tenants.
func System(name string) Actor {
	return Actor{UserID: "00000000-0000-0000-0000-000000000000", Name: name, Role: RoleAdmin, Via: "system"}
}
