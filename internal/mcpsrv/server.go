// Package mcpsrv exposes quikticket over the Model Context Protocol.
//
// Two transports share one tool table:
//   - Streamable HTTP mounted at /mcp inside the API process (servers, agents, IDEs)
//   - stdio via `quikticket mcp --stdio` (desktop clients such as Claude Desktop)
//
// Tools are thin adapters over the same services the REST API calls, so a token can
// never do more through MCP than it could through REST. Identity arrives the same way
// as it does for REST (Authorization: Bearer <token>); the SDK surfaces request headers
// to tool handlers through RequestExtra.Header.
package mcpsrv

import (
	"context"
	"log/slog"
	"net/http"
	"runtime"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/emailin"
	exportsvc "github.com/shaneburrell/quikticket/internal/export"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/imports"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/onboarding"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/reports"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
	"github.com/shaneburrell/quikticket/internal/version"
)

// Identity is who a tool call is executed as, plus the resolved permissions.
type Identity struct {
	Actor tenant.Actor
	Grant authz.Grant
}

// ResolveFunc turns a bearer token into an identity. Implementations must fail closed:
// an unknown or revoked token returns an error, never an anonymous identity.
type ResolveFunc func(ctx context.Context, bearer string) (Identity, error)

// Deps are the collaborators the MCP surface needs.
type Deps struct {
	Logger  *slog.Logger
	Cfg     *config.Config
	Resolve ResolveFunc
	// Pool backs the tools/call audit rows (mcp_tool_calls). Nil skips the
	// audit write; the guard middleware never blocks a call over it.
	Pool *pgxpool.Pool
	// StaticIdentity is used by the stdio transport, where there is no Authorization
	// header per call (the CLI resolves the identity once at startup).
	StaticIdentity *Identity
	// Tickets is the same service the REST handlers call. Nil means the ticket tools are
	// not offered at all, which keeps `mcp --stdio` honest on a machine with no database.
	Tickets TicketService
	// Routing and Notify follow the same rule: nil hides that whole tool family.
	Routing RoutingService
	Notify  NotifyService
	// SLA hides sla_* tools when nil.
	SLA SLAService
	// CMDB hides cmdb_* / ci_* / assets_search / discovery_submit tools when nil.
	CMDB CMDBService
	// Change hides change_* / approvals_pending tools when nil.
	Change ChangeService
	// Problem hides problem_* / incident_* tools when nil.
	Problem ProblemService
	// Oncall hides oncall_* tools when nil.
	Oncall *oncall.Service
	// EmailIn hides email_ingestions when nil.
	EmailIn *emailin.Service
	// Imports hides users_import / tickets_import when nil.
	Imports *imports.Service
	// Export hides tenant_export when nil.
	Export *exportsvc.Service
	// Onboarding hides onboarding_status when nil.
	Onboarding *onboarding.Service
	// Features hides features_list / features_set when nil.
	Features *features.Service
	// Catalog hides catalog_* tools when nil.
	Catalog CatalogService
	// KB hides kb_* tools when nil.
	KB KBService
	// AI hides ai_* tools when nil.
	AI AIService
	// Reports hides reports_summary when nil.
	Reports *reports.Service
	// Audit hides audit_* tools when nil.
	Audit *audit.Service
	// Profile is the shared identity service used by REST and profile_* tools.
	Profile ProfileService
	// Workflow is the shared audited tickets service used by workflow and saved-view tools.
	Workflow WorkflowService
}

// ProfileService is the signed-in user's self-service identity surface.
type ProfileService interface {
	UpdateProfile(ctx context.Context, userID string, in authn.ProfileInput) (repo.User, error)
	ChangePassword(ctx context.Context, userID, current, next string, currentSessionID ...string) error
}

// WorkflowService is the workflow editor and saved-view slice of tickets.Service.
type WorkflowService interface {
	AddWorkflowStatus(context.Context, tickets.WorkflowStatusInput) (repo.Status, error)
	AddWorkflowField(context.Context, tickets.WorkflowFieldInput) (tickets.AddedField, error)
	AddWorkflowTransition(context.Context, tickets.WorkflowTransitionInput) (tickets.AddedTransition, error)
	DeleteStatus(context.Context, string) error
	DeleteField(context.Context, string, string) error
	DeleteTransition(context.Context, string, string, string) error
	ListSavedViews(context.Context, string) ([]repo.SavedView, error)
	SaveView(context.Context, tickets.SaveViewInput) (repo.SavedView, error)
	DeleteSavedView(context.Context, string) error
}

// TicketService is the part of the ticket module the tools need. Depending on an
// interface (not the concrete service) keeps the MCP wiring testable with a stub.
type TicketService interface {
	Schema(ctx context.Context) ([]tickets.SchemaType, error)
	Search(ctx context.Context, f repo.TicketFilter) (tickets.Page, error)
	Get(ctx context.Context, idOrNumber string) (repo.Ticket, error)
	Create(ctx context.Context, in tickets.CreateInput) (repo.Ticket, error)
	Update(ctx context.Context, idOrNumber string, in tickets.UpdateInput) (repo.Ticket, error)
	Transition(ctx context.Context, idOrNumber string, in tickets.TransitionInput) (repo.Ticket, tickets.TransitionView, error)
	Withdraw(ctx context.Context, idOrNumber, comment string) (repo.Ticket, error)
	Merge(ctx context.Context, sourceRef, targetRef, reason string) (repo.Ticket, error)
	ReportPresence(ctx context.Context, idOrNumber, state string) ([]tickets.PresenceEntry, error)
	AddComment(ctx context.Context, idOrNumber, body, visibility, kind string, opts ...tickets.CommentOptions) (repo.Comment, error)
	Rate(ctx context.Context, idOrNumber string, score int, comment string) (repo.Rating, error)
	Comments(ctx context.Context, idOrNumber string) ([]repo.Comment, error)
	Links(ctx context.Context, idOrNumber string) ([]repo.Link, error)
	Transitions(ctx context.Context, idOrNumber string) ([]tickets.TransitionView, error)
	MyQueue(ctx context.Context, limit int) (tickets.Queue, error)
	Bulk(ctx context.Context, in tickets.BulkInput) (tickets.BulkResult, error)
	ListMacros(ctx context.Context) ([]repo.Macro, error)
	UpsertMacro(ctx context.Context, in tickets.MacroInput) (repo.Macro, error)
	DeleteMacro(ctx context.Context, idOrName string) error
	ApplyMacro(ctx context.Context, ticketRef, macroRef string, dryRun bool) (tickets.MacroApplicationResult, error)
	ListChecklist(ctx context.Context, ticketRef string) ([]repo.ChecklistItem, error)
	UpsertChecklistItem(ctx context.Context, ticketRef string, in tickets.ChecklistInput) (repo.ChecklistItem, error)
	ToggleChecklistItem(ctx context.Context, ticketRef, itemID string, done bool) (repo.ChecklistItem, error)
	LogTime(ctx context.Context, ticketRef string, in tickets.TimeLogInput) (repo.TimeEntry, error)
	ListTimeEntries(ctx context.Context, ticketRef string) ([]repo.TimeEntry, error)
}

// NewDeps builds the complete MCP service graph. HTTP and stdio both pass
// through completeDeps before registration, so a transport cannot silently
// expose a smaller or less-audited product surface.
func NewDeps(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) Deps {
	return completeDeps(Deps{Cfg: cfg, Pool: pool, Logger: logger})
}

func completeDeps(deps Deps) Deps {
	if deps.Cfg == nil || deps.Pool == nil {
		return deps
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}

	if deps.Audit == nil {
		deps.Audit = audit.New(deps.Cfg, deps.Pool, deps.Logger)
	}
	if deps.Profile == nil {
		deps.Profile = authn.NewService(deps.Cfg, deps.Pool, deps.Logger)
	}

	routingSvc, _ := deps.Routing.(*routing.Service)
	if deps.Routing == nil {
		routingSvc = routing.New(deps.Cfg, deps.Pool, deps.Logger)
		deps.Routing = routingSvc
	}
	slaSvc, _ := deps.SLA.(*sla.Service)
	if deps.SLA == nil {
		slaSvc = sla.New(deps.Cfg, deps.Pool, deps.Logger, nil)
		deps.SLA = slaSvc
	}
	cmdbSvc, _ := deps.CMDB.(*cmdb.Service)
	if deps.CMDB == nil {
		cmdbSvc = cmdb.New(deps.Cfg, deps.Pool, deps.Logger)
		deps.CMDB = cmdbSvc
	}
	changeSvc, _ := deps.Change.(*change.Service)
	if deps.Change == nil {
		changeSvc = change.New(deps.Cfg, deps.Pool, deps.Logger)
		deps.Change = changeSvc
	}
	if deps.Problem == nil {
		deps.Problem = problem.New(deps.Cfg, deps.Pool, deps.Logger)
	}
	if deps.Features == nil {
		deps.Features = features.New(deps.Pool)
	}

	ticketSvc, _ := deps.Tickets.(*tickets.Service)
	if deps.Tickets == nil {
		ticketSvc = tickets.New(deps.Cfg, deps.Pool, deps.Logger)
		deps.Tickets = ticketSvc
	}
	if ticketSvc != nil {
		if routingSvc != nil {
			ticketSvc.SetRouter(routingSvc)
		}
		if slaSvc != nil {
			ticketSvc.SetSLA(slaSvc)
		}
		ticketSvc.WithAudit(deps.Audit)
		if deps.Workflow == nil {
			deps.Workflow = ticketSvc
		}
	}
	if slaSvc != nil {
		slaSvc.WithAudit(deps.Audit)
	}

	if deps.Notify == nil {
		notifySvc := notify.New(deps.Cfg, deps.Pool, deps.Logger)
		notifySvc.WithAudit(deps.Audit)
		deps.Notify = notifySvc
	}
	if deps.Oncall == nil && routingSvc != nil {
		deps.Oncall = oncall.New(deps.Cfg, deps.Pool, deps.Logger, routingSvc)
	}
	if deps.EmailIn == nil && ticketSvc != nil {
		deps.EmailIn = emailin.New(deps.Cfg, deps.Pool, deps.Logger, ticketSvc)
	}
	if deps.Imports == nil && ticketSvc != nil {
		deps.Imports = imports.New(deps.Cfg, deps.Pool, ticketSvc)
	}
	if deps.Export == nil {
		deps.Export = exportsvc.New(deps.Pool, nil)
	}
	if deps.Onboarding == nil {
		deps.Onboarding = onboarding.New(deps.Pool)
	}
	if deps.Reports == nil {
		deps.Reports = reports.New(deps.Cfg, deps.Pool, deps.Logger)
	}

	aiSvc, _ := deps.AI.(*ai.Service)
	if deps.AI == nil {
		aiSvc = ai.New(deps.Cfg, deps.Pool, deps.Logger)
		aiSvc.SetGate(deps.Features)
		deps.AI = aiSvc
	}
	kbSvc, _ := deps.KB.(*kb.Service)
	if deps.KB == nil {
		kbSvc = kb.New(deps.Cfg, deps.Pool, deps.Logger)
		deps.KB = kbSvc
	}
	if kbSvc != nil && aiSvc != nil {
		kbSvc.SetAI(aiSvc)
	}
	if aiSvc != nil && ticketSvc != nil {
		aiSvc.SetTickets(ticketSvc)
	}
	if p, ok := deps.Problem.(*problem.Service); ok && p != nil && ticketSvc != nil {
		p.SetTickets(ticketSvc)
	}
	if deps.Catalog == nil && ticketSvc != nil && changeSvc != nil {
		deps.Catalog = catalog.New(deps.Cfg, deps.Pool, deps.Logger, ticketSvc, changeSvc)
	}

	return deps
}

// Build creates the MCP server with its tool set. Each domain day appends a tools file,
// keeping the whole AI surface readable from one place.
func Build(deps Deps) *mcp.Server {
	deps = completeDeps(deps)
	s := mcp.NewServer(
		&mcp.Implementation{Name: "quikticket", Version: version.Version},
		&mcp.ServerOptions{
			Instructions: "quikticket is an AI-first ITSM platform. Call server_info then " +
				"whoami to learn what this token may do. Ticket, CMDB, change and KB tools " +
				"follow the same permission model as the REST API. Destructive tools require " +
				"confirm:true.",
		},
	)

	registerServerTools(s, deps)
	registerProfileTools(s, deps)
	registerWorkflowTools(s, deps)
	if deps.Tickets != nil {
		registerTicketTools(s, deps)
	}
	if deps.Routing != nil {
		registerRoutingTools(s, deps)
	}
	if deps.Notify != nil {
		registerNotifyTools(s, deps)
	}
	if deps.SLA != nil {
		registerSLATools(s, deps)
	}
	if deps.CMDB != nil {
		registerCMDBTools(s, deps)
	}
	if deps.Catalog != nil {
		registerCatalogTools(s, deps)
	}
	if deps.KB != nil {
		registerKBTools(s, deps)
	}
	if deps.AI != nil {
		registerAITools(s, deps)
	}
	if deps.Change != nil {
		registerChangeTools(s, deps)
	}
	if deps.Oncall != nil {
		registerOncallTools(s, deps)
	}
	if deps.Problem != nil {
		registerProblemTools(s, deps)
	}
	if deps.EmailIn != nil {
		registerEmailInTools(s, deps)
	}
	if deps.Imports != nil {
		registerImportTools(s, deps)
	}
	if deps.Export != nil {
		registerExportTools(s, deps)
	}
	if deps.Onboarding != nil {
		registerOnboardingTools(s, deps)
	}
	if deps.Features != nil {
		registerFeaturesTools(s, deps)
	}
	registerReportTools(s, deps)
	registerAuditTools(s, deps)
	registerResources(deps, s)
	installGuards(deps, s)
	return s
}

func registerServerTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "server_info",
		Description: "Report quikticket build, protocol and module availability. Call first.",
		Annotations: &mcp.ToolAnnotations{Title: "Server info", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, serverInfoOut, error) {
		return nil, serverInfoOut{
			Version:    version.Version,
			Commit:     version.Commit,
			GoVersion:  runtime.Version(),
			Env:        deps.Cfg.Env,
			Modules:    []string{"identity", "tickets", "queues", "sla", "cmdb", "change", "catalog", "kb", "ai"},
			AuthNote:   "Send Authorization: Bearer <quikticket API token>; tokens are scoped and audited.",
			ProtocolOK: true,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "whoami",
		Description: "Return the identity, tenant, role and effective permissions of the caller.",
		Annotations: &mcp.ToolAnnotations{Title: "Who am I", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, whoamiOut, error) {
		id, err := deps.identity(ctx, req)
		if err != nil {
			return nil, whoamiOut{Authenticated: false, Via: "anonymous", Reason: errText(err)}, nil
		}
		perms := id.Grant.Permissions
		if len(id.Actor.Scopes) > 0 {
			perms = id.Grant.Effective()
		}
		out := whoamiOut{
			Authenticated: true, UserID: id.Actor.UserID, Email: id.Actor.Email,
			Name: id.Actor.Name, Tenant: id.Actor.Tenant, Role: id.Actor.Role,
			Via: id.Actor.Via, Permissions: perms, Scopes: id.Actor.Scopes,
		}
		if deps.Pool != nil && id.Actor.UserID != "" {
			if u, err := repo.NewIdentity(deps.Pool).UserByID(ctx, id.Actor.UserID); err == nil {
				out.Title, out.Phone, out.Locale, out.Timezone = u.Title, u.Phone, u.Locale, u.Timezone
			}
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "permissions_check",
		Description: "Ask whether the caller may perform a permission, e.g. tickets:transition. " +
			"Use before attempting an action you are unsure about.",
		Annotations: &mcp.ToolAnnotations{Title: "Can I?", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in permissionCheckIn) (*mcp.CallToolResult, permissionCheckOut, error) {
		id, err := deps.identity(ctx, req)
		if err != nil {
			return nil, permissionCheckOut{Allowed: false, Reason: "not_authenticated"}, nil
		}
		allowed := id.Grant.Allows(in.Permission)
		return nil, permissionCheckOut{
			Permission: in.Permission, Allowed: allowed, Role: id.Actor.Role,
			Reason: map[bool]string{true: "granted", false: "role and scopes do not grant this permission"}[allowed],
		}, nil
	})
}

// caller resolves who is asking. Tool handlers then use Identity.Context so the service
// layer sees the actor and grant exactly as the REST middleware would.
func (d Deps) caller(ctx context.Context, req *mcp.CallToolRequest) (Identity, error) {
	return d.identity(ctx, req)
}

// identity resolves the caller for a tool invocation.
func (d Deps) identity(ctx context.Context, req *mcp.CallToolRequest) (Identity, error) {
	bearer := ""
	if req != nil && req.Extra != nil && req.Extra.Header != nil {
		bearer = bearerFrom(req.Extra.Header)
	}
	return d.identityBearer(ctx, bearer)
}

type permissionCheckIn struct {
	Permission string `json:"permission" jsonschema:"permission name to test, for example tickets:read"`
}

type permissionCheckOut struct {
	Permission string `json:"permission"`
	Allowed    bool   `json:"allowed"`
	Role       string `json:"role,omitempty"`
	Reason     string `json:"reason"`
}

// serverInfoOut is the server_info response payload.
type serverInfoOut struct {
	Version    string   `json:"version"`
	Commit     string   `json:"commit"`
	GoVersion  string   `json:"go_version"`
	Env        string   `json:"env"`
	Modules    []string `json:"modules"`
	AuthNote   string   `json:"auth_note"`
	ProtocolOK bool     `json:"protocol_ok"`
}

// whoamiOut is the whoami response payload.
type whoamiOut struct {
	Authenticated bool     `json:"authenticated"`
	UserID        string   `json:"user_id,omitempty"`
	Email         string   `json:"email,omitempty"`
	Name          string   `json:"name,omitempty"`
	Title         string   `json:"title,omitempty"`
	Phone         string   `json:"phone,omitempty"`
	Locale        string   `json:"locale,omitempty"`
	Timezone      string   `json:"timezone,omitempty"`
	Tenant        string   `json:"tenant,omitempty"`
	Role          string   `json:"role,omitempty"`
	Via           string   `json:"via"`
	Permissions   []string `json:"permissions,omitempty"`
	Scopes        []string `json:"scopes,omitempty"`
	Reason        string   `json:"reason,omitempty"`
}

// NewHandler returns the Streamable HTTP handler served at /mcp.
func NewHandler(deps Deps) http.Handler {
	if deps.Cfg.MCP.RequireToken {
		deps.Logger.Info("mcp: bearer token required")
	} else if deps.Cfg.Env != "prod" {
		deps.Logger.Warn("mcp: tools that need identity will refuse anonymous callers; set QUIK_MCP_REQUIRE_TOKEN=true to reject the connection outright")
	}
	server := Build(deps)
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Logger:       deps.Logger.With("component", "mcp"),
		JSONResponse: true,
	})
	return http.MaxBytesHandler(requireBearer(deps.Cfg, deps.Logger, handler), deps.Cfg.MCP.MaxReqSizeBytes)
}

// NewStdio serves the MCP server over stdin/stdout until ctx is cancelled.
func NewStdio(ctx context.Context, deps Deps) error {
	return Build(deps).Run(ctx, &mcp.StdioTransport{})
}

// requireBearer rejects anonymous connections when the deployment demands tokens, so
// unauthenticated traffic never reaches tool dispatch.
func requireBearer(cfg *config.Config, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.MCP.RequireToken && bearerFrom(r.Header) == "" {
			logger.Warn("mcp: rejected anonymous request", "remote", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", `Bearer realm="quikticket"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"https://quikticket.dev/errors/unauthorized","title":"Unauthorized","status":401,"code":"missing_token","detail":"provide Authorization: Bearer <quikticket API token>"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerFrom(h http.Header) string {
	v := h.Get("Authorization")
	if v == "" {
		return ""
	}
	parts := strings.Fields(v)
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		return parts[1]
	}
	return ""
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
