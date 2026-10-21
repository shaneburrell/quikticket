// Package authz is the single place that decides whether an actor may do something.
//
// Both the REST handlers and the MCP tools call Can(), so an API token can never do
// more over MCP than it can over REST. Permissions are flat strings ("tickets:update")
// with a "*" wildcard; roles map to permission sets and custom roles may narrow them.
package authz

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Permission names. Grouped by module so the UI can render a matrix.
const (
	TicketsRead = "tickets:read"
	// TicketsReadAll is what separates staff from end users: without it a caller may
	// only see tickets they opened or follow. See tickets.OwnOnlyFor.
	TicketsReadAll    = "tickets:read_all"
	TicketsCreate     = "tickets:create"
	TicketsUpdate     = "tickets:update"
	TicketsAssign     = "tickets:assign"
	TicketsTransition = "tickets:transition"
	TicketsDelete     = "tickets:delete"

	CMDBRead  = "cmdb:read"
	CMDBWrite = "cmdb:write"
	CMDBSync  = "cmdb:sync"

	ChangeRead      = "change:read"
	ChangeCreate    = "change:create"
	ChangeApprove   = "change:approve"
	ChangeImplement = "change:implement"

	// Problem management (Day 14): problems are staff-facing root-cause
	// records; incident:declare covers declaring a major incident, posting
	// comms, resolving, and completing the PIR — one permission because one
	// crew workflow (PBR would be over-knobbing an MVP).
	ProblemRead    = "problem:read"
	ProblemWrite   = "problem:write"
	IncidentManage = "incident:declare"

	KBRead    = "kb:read"
	KBWrite   = "kb:write"
	KBPublish = "kb:publish"

	// Catalog: browsing is universal (requesters live here), ordering needs
	// nothing extra (any ticket-raiser can shop), publishing items is staff.
	CatalogRead   = "catalog:read"
	CatalogOrder  = "catalog:order"
	CatalogManage = "catalog:manage"

	SLARead   = "sla:read"
	SLAConfig = "sla:configure"

	// Routing covers groups, queues, rules, and outbound webhooks: reading is a
	// staff capability, changing them is a manager capability.
	RoutingRead   = "routing:read"
	RoutingManage = "routing:manage"

	ReportRead = "report:read"

	// AuditRead opens the tamper-evident trail: who did what, plus the
	// chain-integrity verifier. Governance is a management capability, so
	// managers (and admins via the wildcard) get it; agents do not.
	AuditRead = "audit:read"

	UserRead   = "user:read"
	UserInvite = "user:invite"
	UserManage = "user:manage"

	// TenantExport opens the whole-tenant data bundle (GDPR / exit
	// portability). It is intentionally not in any built-in role except the
	// admin wildcard: exporting everything is an owner-level act.
	TenantExport = "tenant:export"

	// FeatureManage toggles per-tenant feature flags. Same owner-level
	// reasoning as TenantExport: flipping a module off changes what every
	// user of the tenant can do.
	FeatureManage = "feature:manage"

	TokenManage = "token:manage"
	AdminAll    = "admin:*"
	SystemAll   = "*"
)

// All returns every known permission, for the role editor UI and docs.
func All() []string {
	out := []string{
		TicketsRead, TicketsReadAll, TicketsCreate, TicketsUpdate, TicketsAssign, TicketsTransition, TicketsDelete,
		CMDBRead, CMDBWrite, CMDBSync,
		ChangeRead, ChangeCreate, ChangeApprove, ChangeImplement,
		ProblemRead, ProblemWrite, IncidentManage,
		KBRead, KBWrite, KBPublish,
		CatalogRead, CatalogOrder, CatalogManage,
		SLARead, SLAConfig,
		ReportRead, AuditRead,
		RoutingRead, RoutingManage,
		UserRead, UserInvite, UserManage,
		TenantExport, FeatureManage, TokenManage, AdminAll,
	}
	sort.Strings(out)
	return out
}

// defaultRoles is the built-in permission matrix. Keeping it in code (not the database)
// means adding a permission is one reviewable diff, and tenants only ever narrow it.
var defaultRoles = map[string][]string{
	tenant.RoleAdmin: {SystemAll},
	tenant.RoleManager: {
		TicketsRead, TicketsReadAll, TicketsCreate, TicketsUpdate, TicketsAssign, TicketsTransition,
		CMDBRead, CMDBWrite, CMDBSync,
		ChangeRead, ChangeCreate, ChangeApprove, ChangeImplement,
		ProblemRead, ProblemWrite, IncidentManage,
		KBRead, KBWrite, KBPublish,
		CatalogRead, CatalogOrder, CatalogManage,
		SLARead, SLAConfig, ReportRead, AuditRead,
		RoutingRead, RoutingManage,
		UserRead, UserInvite,
	},
	tenant.RoleAgent: {
		TicketsRead, TicketsReadAll, TicketsCreate, TicketsUpdate, TicketsAssign, TicketsTransition,
		CMDBRead, CMDBWrite,
		ChangeRead, ChangeCreate,
		ProblemRead, ProblemWrite, IncidentManage,
		KBRead, KBWrite,
		CatalogRead, CatalogOrder,
		SLARead, ReportRead,
		RoutingRead,
	},
	tenant.RoleRequester: {
		TicketsRead, TicketsCreate,
		KBRead, CatalogRead, CatalogOrder,
	},
	tenant.RoleReadonly: {
		TicketsRead, TicketsReadAll, CMDBRead, ChangeRead, KBRead, CatalogRead,
		ProblemRead,
		SLARead, ReportRead, UserRead,
		RoutingRead,
	},
}

// DefaultPermissions returns the built-in permission list for a role name.
func DefaultPermissions(role string) []string {
	if perms, ok := defaultRoles[role]; ok {
		out := make([]string, len(perms))
		copy(out, perms)
		return out
	}
	return nil
}

// Roles lists the built-in role names.
func Roles() []string {
	out := make([]string, 0, len(defaultRoles))
	for r := range defaultRoles {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// Grant is the resolved authority of one caller: the role it holds plus the effective
// permission list (role defaults narrowed by custom grants or token scopes).
type Grant struct {
	Role        string
	Permissions []string
	// Scopes narrows the grant further; empty means "no extra narrowing".
	Scopes []string
}

// Allows reports whether the grant contains perm, honouring "*" and "module:*".
func (g Grant) Allows(perm string) bool {
	candidates := g.Permissions
	if len(g.Scopes) > 0 {
		candidates = g.narrowed()
		if len(candidates) == 0 {
			// Scopes that the role does not actually hold grant nothing: fail closed.
			return false
		}
	}
	for _, p := range candidates {
		if matches(p, perm) {
			return true
		}
	}
	return false
}

// narrowed keeps only the scopes the role itself would allow, so a token can shrink
// authority but never widen it. A role of "*" (admin) passes any known scope through,
// which is why plain set intersection is not enough here.
func (g Grant) narrowed() []string {
	var out []string
	for _, scope := range g.Scopes {
		for _, held := range g.Permissions {
			if matches(held, scope) {
				out = append(out, scope)
				break
			}
		}
	}
	return out
}

// Effective returns the permissions that actually apply after scopes are taken into
// account, which is what a caller should be told it may do.
func (g Grant) Effective() []string {
	if len(g.Scopes) == 0 {
		return g.Permissions
	}
	return g.narrowed()
}

// matches expands wildcards on the left-hand side only: a grant of "tickets:*" allows
// "tickets:read", never the other way round.
func matches(granted, wanted string) bool {
	if granted == SystemAll || granted == wanted {
		return true
	}
	if strings.HasSuffix(granted, ":*") {
		prefix := strings.TrimSuffix(granted, "*")
		return strings.HasPrefix(wanted, prefix)
	}
	return false
}

// GrantFor resolves the effective permissions for an actor: the role defaults plus any
// custom role permissions loaded by the auth middleware, intersected with token scopes.
func GrantFor(actor tenant.Actor, customRolePermissions []string) Grant {
	perms := DefaultPermissions(actor.Role)
	if len(customRolePermissions) > 0 {
		// Custom roles replace the default set for that role name.
		perms = customRolePermissions
	}
	return Grant{Role: actor.Role, Permissions: perms, Scopes: actor.Scopes}
}

type grantKey struct{}

// WithGrant caches the resolved grant on ctx so middleware resolves it once per request.
func WithGrant(ctx context.Context, g Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// GrantFrom returns the cached grant, resolving a fresh one from the actor if absent.
func GrantFrom(ctx context.Context) (Grant, bool) {
	if g, ok := ctx.Value(grantKey{}).(Grant); ok {
		return g, true
	}
	actor, ok := tenant.FromContext(ctx)
	if !ok {
		return Grant{}, false
	}
	return GrantFor(actor, nil), true
}

// Can answers "may this request do perm?". It is the only authorization question the
// rest of the codebase asks.
func Can(ctx context.Context, perm string) bool {
	g, ok := GrantFrom(ctx)
	if !ok {
		return false
	}
	return g.Allows(perm)
}

// Err is the sentinel handlers translate into 403.
type ErrDenied struct{ Permission string }

func (e ErrDenied) Error() string {
	if e.Permission == "" {
		return "permission denied"
	}
	return "permission denied: requires " + e.Permission
}

// ErrNoActor is returned by Require when the context carries no identity at all,
// so handlers can answer 401 (sign in) rather than 403 (signed in, not allowed).
var ErrNoActor = errors.New("authz: no actor on context")

// Require returns ErrNoActor when there is no identity and an ErrDenied when the
// caller lacks perm, for service-layer checks.
func Require(ctx context.Context, perm string) error {
	g, ok := GrantFrom(ctx)
	if !ok {
		return ErrNoActor
	}
	if g.Allows(perm) {
		return nil
	}
	return ErrDenied{Permission: perm}
}
