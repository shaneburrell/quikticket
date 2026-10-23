// Package httpapi wires the chi router, middleware and HTTP handlers.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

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
	"github.com/shaneburrell/quikticket/internal/mcpsrv"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/onboarding"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/reports"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Server holds the dependencies handlers need.
type Server struct {
	Cfg     *config.Config
	Pool    *pgxpool.Pool
	Logger  *slog.Logger
	Reg     *prometheus.Registry
	Metrics *Metrics
	Auth    *authn.Service
	// Tickets is the ticket module service. REST handlers and MCP tools call the same
	// methods, which is what keeps their permissions identical.
	Tickets *tickets.Service
	// Routing owns groups/queues/rules; Notify owns the inbox, prefs, webhooks, SSE.
	Routing *routing.Service
	Notify  *notify.Service
	// SLA owns calendars, policies, timers, and the breach reporting.
	SLA *sla.Service
	// CMDB owns the service registry: CIs, relationships, blast radius, assets.
	CMDB *cmdb.Service
	// Change owns change management and the generic approval engine.
	Change *change.Service
	// Problem owns problem records (RCA) and major-incident declarations.
	Problem *problem.Service
	// Oncall owns the shift store behind the routing on_call strategy.
	Oncall *oncall.Service
	// EmailIn exposes the inbound e-mail ledger (read side; the poller
	// itself runs in the worker).
	EmailIn *emailin.Service
	// Imports is the bulk CSV seam (users → invites, tickets).
	Imports *imports.Service
	// Export is the whole-tenant data bundle (GDPR / exit portability).
	Export *exportsvc.Service
	// Onboarding answers "what is left to set up" for the tenant.
	Onboarding *onboarding.Service
	// Features is the per-tenant flag surface (list for all, toggle for owners).
	Features *features.Service
	// Catalog owns request-catalog items and orders (fulfilled via tickets).
	Catalog *catalog.Service
	// KB owns spaces and the versioned article review workflow.
	KB *kb.Service
	// AI exposes triage/similarity/summarize; keyword-only without a provider.
	AI *ai.Service
	// Reports owns the read-only dashboard aggregates (CSAT, SLA attainment…).
	Reports *reports.Service
	// Audit owns the tamper-evident governance trail.
	Audit *audit.Service
	// limiter backs the rate-limit middleware; created in NewRouter when unset.
	limiter *limiter
}

// NewRouter builds the fully configured HTTP handler.
func NewRouter(srv *Server) http.Handler {
	r := chi.NewRouter()

	if srv.limiter == nil {
		srv.limiter = newLimiter()
	}

	// RequestID wraps Recoverer so a panic log includes the correlation id.
	r.Use(RequestID(srv.Cfg.Security.TrustedProxies))
	r.Use(Recoverer(srv.Logger))
	r.Use(RealIP(srv.Cfg.Security.TrustedProxies))
	r.Use(AccessLog(srv.Logger))
	r.Use(SecurityHeaders(strings.HasPrefix(srv.Cfg.PublicURL, "https://")))
	r.Use(MaxBody(srv.Cfg.Rate.MaxBodyBytes))
	r.Use(srv.Metrics.Middleware)
	// SSE gets neither gzip nor the request deadline: compression buffers events
	// out of the stream and a 60s timeout would cut every long-lived connection.
	// Every other route keeps both.
	compress := middleware.Compress(5, "gzip")
	timeout := middleware.Timeout(60 * time.Second)
	r.Use(func(next http.Handler) http.Handler {
		timed := timeout(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if streamPath(req.URL.Path) {
				w.Header().Set("Cache-Control", "no-store")
				next.ServeHTTP(w, req)
				return
			}
			compress(timed).ServeHTTP(w, req)
		})
	})

	corsHandler := cors.New(cors.Options{
		AllowedOrigins:   srv.Cfg.Security.AllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PATCH", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type", "X-Request-Id", "X-CSRF-Token", "Idempotency-Key", "If-Match"},
		ExposedHeaders:   []string{"X-Request-Id", "ETag"},
		AllowCredentials: true,
		MaxAge:           300,
	}).Handler

	r.Use(func(next http.Handler) http.Handler {
		return corsHandler(next)
	})

	// Ops endpoints: no auth, safe payload.
	r.Get("/healthz", srv.handleHealthz)
	r.Get("/readyz", srv.handleReadyz)
	r.Get("/version", srv.handleVersion)

	// Prometheus metrics on their own port when configured, otherwise on the main mux.
	if srv.Cfg.MetricsAddr == "" {
		r.Handle("/metrics", srv.Metrics.Handler())
	}

	// MCP endpoint (Streamable HTTP). Identity is resolved from the same bearer tokens
	// the REST API accepts, so tool permissions can never exceed REST permissions.
	if srv.Cfg.MCP.Enabled {
		deps := mcpsrv.Deps{
			Logger:     srv.Logger,
			Cfg:        srv.Cfg,
			Pool:       srv.Pool,
			Tickets:    srv.Tickets,
			Routing:    srv.Routing,
			Notify:     srv.Notify,
			SLA:        srv.SLA,
			CMDB:       srv.CMDB,
			Change:     srv.Change,
			Problem:    srv.Problem,
			Oncall:     srv.Oncall,
			EmailIn:    srv.EmailIn,
			Imports:    srv.Imports,
			Export:     srv.Export,
			Onboarding: srv.Onboarding,
			Features:   srv.Features,
			Catalog:    srv.Catalog,
			KB:         srv.KB,
			AI:         srv.AI,
			Reports:    srv.Reports,
			Audit:      srv.Audit,
			Resolve: func(ctx context.Context, bearer string) (mcpsrv.Identity, error) {
				actor, hit, err := srv.Auth.ActorFromToken(ctx, bearer)
				if err != nil {
					return mcpsrv.Identity{}, err
				}
				custom, err := srv.customRolePermissions(ctx, actor)
				if err != nil {
					// fail closed: never fall back to default grants on a lookup error
					return mcpsrv.Identity{}, err
				}
				srv.Auth.TouchCredential(ctx, "", hit.Token.ID)
				return mcpsrv.Identity{
					Actor: actor,
					Grant: authz.GrantFor(actor, custom),
				}, nil
			},
		}
		mount := mcpsrv.NewHandler(deps)
		// MCP clients hammer list/change endpoints far harder than humans click,
		// so the tool-call budget is separately configurable (and wider).
		mount = srv.RateLimit(srv.Cfg.MCP.CallsPerSecond, srv.Cfg.MCP.CallBurst, RateKeyMCP)(mount)
		r.Handle("/mcp", mount)
		r.Handle("/mcp/*", mount)
		r.Get("/.well-known/oauth-protected-resource", srv.handleProtectedResource)
	}

	// Versioned API. Every /api/v1 route runs the auth resolver; routes then decide
	// whether an identity is required.
	r.Route("/api/v1", func(api chi.Router) {
		// Two buckets: the IP bucket (cheap socket-level throttle that also
		// covers unauthenticated probes) and a per-principal bucket applied
		// after auth resolves the actor (per token, else per user).
		api.Use(srv.RateLimit(srv.Cfg.Rate.IPPerSecond, srv.Cfg.Rate.IPBurst, RateKeyIP))
		api.Use(srv.Authenticate)
		api.Use(srv.RateLimit(srv.Cfg.Rate.RequestsPerSecond, srv.Cfg.Rate.Burst, RateKeyPrincipal))
		// Personalized JSON has no business in any shared cache, and an absent
		// Cache-Control invites heuristic caching (measured: no response
		// carried the header). Routes that deliberately publish cacheable
		// content — the OpenAPI spec with its ETag — Set their own value
		// afterwards, and the handler's wins by overwriting the default.
		api.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				next.ServeHTTP(w, r)
			})
		})
		// URL text reaches Postgres (search terms, refs, filters) and the
		// database rejects NUL bytes and invalid UTF-8 mid-query — measured
		// 500s on q=%00 and /tickets/%00. The JSON body already refuses NUL
		// at decode; the URL gets the same citizenship, earlier and cheaper
		// than an identity lookup. No matching value could ever be stored,
		// so refusing is always honest.
		api.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.ContainsRune(r.URL.Path, 0) || !utf8.ValidString(r.URL.Path) {
					writeProblem(w, r, http.StatusBadRequest, "invalid_text", "url must not contain NUL or invalid UTF-8")
					return
				}
				for _, vs := range r.URL.Query() {
					for _, v := range vs {
						if strings.ContainsRune(v, 0) || !utf8.ValidString(v) {
							writeProblem(w, r, http.StatusBadRequest, "invalid_text", "query must not contain NUL or invalid UTF-8")
							return
						}
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		api.Get("/ping", srv.handlePing)
		api.Get("/stats", srv.handleStats)
		api.Get("/whoami", srv.handleWhoami)
		// Public contract: clients and agents read the API surface without
		// credentials, so discovering quikticket is never a permission problem.
		api.Get("/openapi.yaml", srv.handleOpenAPI)

		// Unauthenticated credential exchange.
		api.Post("/auth/login", srv.handleLogin)
		api.Post("/auth/invite/accept", srv.handleAcceptInvite)
		// Public reset and OIDC, plus signed-in profile routes. The method
		// applies RequireAuth itself to the /me paths.
		srv.mountProfile(api)

		// Signed-in area. CSRF applies to cookie sessions only (see CSRF middleware).
		api.Group(func(auth chi.Router) {
			auth.Use(srv.RequireAuth)
			auth.Use(srv.CSRF)
			// POSTs carrying Idempotency-Key get replay semantics (see
			// idempotency.go); everything else passes through untouched.
			auth.Use(srv.idempotency)

			auth.Post("/auth/logout", srv.handleLogout)
			// RFC 7662-style token introspection (own token, or token:manage).
			auth.Post("/oauth/introspect", srv.handleIntrospect)
			// The catalogue and the tenant role matrix are the admin editor's
			// data. whoami already returns the caller's own permissions.
			auth.Get("/auth/permissions", srv.RequirePerm(authz.TokenManage)(srv.handlePermissions))
			auth.Get("/auth/roles", srv.RequirePerm(authz.TokenManage)(srv.handleRoles))
			auth.Post("/auth/invite", srv.RequirePerm(authz.UserInvite)(srv.handleInvite))

			auth.Get("/tokens", srv.RequirePerm(authz.TokenManage)(srv.handleListTokens))
			auth.Post("/tokens", srv.RequirePerm(authz.TokenManage)(srv.handleCreateToken))
			auth.Delete("/tokens/{id}", srv.RequirePerm(authz.TokenManage)(srv.handleRevokeToken))

			// Tickets. Route-level guards are the cheap first line; each service method
			// checks again (with finer rules), so a missed route cannot grant access.
			auth.Get("/ticket-schema", srv.RequirePerm(authz.TicketsRead)(srv.handleTicketSchema))
			srv.mountWorkflow(auth)
			auth.Get("/saved-views", srv.RequirePerm(authz.TicketsRead)(srv.handleSavedViewsList))
			auth.Post("/saved-views", srv.RequirePerm(authz.TicketsRead)(srv.handleSavedViewSave))
			auth.Delete("/saved-views/{id}", srv.RequirePerm(authz.TicketsRead)(srv.handleSavedViewDelete))
			auth.Get("/tickets/queue", srv.RequirePerm(authz.TicketsRead)(srv.handleMyQueue))
			// Bulk intentionally has no route-level permission: each row goes through the
			// same service methods as a single edit, so the guard is per action (assign,
			// transition, update) rather than per endpoint.
			auth.Post("/tickets/bulk", srv.handleBulkTickets)
			auth.Get("/tickets", srv.RequirePerm(authz.TicketsRead)(srv.handleListTickets))
			auth.Post("/tickets", srv.RequirePerm(authz.TicketsCreate)(srv.handleCreateTicket))
			auth.Get("/tickets/{id}", srv.RequirePerm(authz.TicketsRead)(srv.handleGetTicket))
			auth.Patch("/tickets/{id}", srv.RequirePerm(authz.TicketsUpdate)(srv.handleUpdateTicket))
			auth.Delete("/tickets/{id}", srv.RequirePerm(authz.TicketsDelete)(srv.handleDeleteTicket))

			auth.Get("/tickets/{id}/transitions", srv.RequirePerm(authz.TicketsRead)(srv.handleTicketTransitions))
			auth.Post("/tickets/{id}/transition", srv.RequirePerm(authz.TicketsTransition)(srv.handleTransition))
			// The requester's own edge (see tickets.Service.Withdraw):
			// authorization is inside the service — ownership + status gates,
			// not a role permission — so no RequirePerm here.
			auth.Post("/tickets/{id}/withdraw", srv.handleWithdraw)
			auth.Post("/tickets/{id}/merge", srv.RequirePerm(authz.TicketsUpdate)(srv.handleMergeTicket))
			auth.Get("/tickets/{id}/presence", srv.RequirePerm(authz.TicketsRead)(srv.handleListPresence))
			auth.Post("/tickets/{id}/presence", srv.RequirePerm(authz.TicketsRead)(srv.handleReportPresence))
			auth.Get("/macros", srv.RequirePerm(authz.TicketsAssign)(srv.handleListMacros))
			auth.Post("/macros", srv.RequirePerm(authz.TicketsAssign)(srv.handleUpsertMacro))
			auth.Delete("/macros/{id}", srv.RequirePerm(authz.TicketsAssign)(srv.handleDeleteMacro))
			auth.Post("/tickets/{id}/macro", srv.RequirePerm(authz.TicketsAssign)(srv.handleApplyMacro))
			auth.Get("/tickets/{id}/checklist", srv.RequirePerm(authz.TicketsRead)(srv.handleListChecklist))
			auth.Post("/tickets/{id}/checklist", srv.RequirePerm(authz.TicketsUpdate)(srv.handleUpsertChecklist))
			auth.Patch("/tickets/{id}/checklist/{item}", srv.RequirePerm(authz.TicketsUpdate)(srv.handleToggleChecklist))
			auth.Delete("/tickets/{id}/checklist/{item}", srv.RequirePerm(authz.TicketsUpdate)(srv.handleDeleteChecklist))
			auth.Get("/tickets/{id}/time", srv.RequirePerm(authz.TicketsAssign)(srv.handleListTimeEntries))
			auth.Post("/tickets/{id}/time", srv.RequirePerm(authz.TicketsAssign)(srv.handleLogTime))
			auth.Get("/tickets/{id}/comments", srv.RequirePerm(authz.TicketsRead)(srv.handleListComments))
			auth.Post("/tickets/{id}/comments", srv.RequirePerm(authz.TicketsRead)(srv.handleAddComment))
			auth.Get("/tickets/{id}/activities", srv.RequirePerm(authz.TicketsRead)(srv.handleListActivities))
			auth.Get("/tickets/{id}/links", srv.RequirePerm(authz.TicketsRead)(srv.handleListLinks))
			auth.Post("/tickets/{id}/links", srv.RequirePerm(authz.TicketsUpdate)(srv.handleAddLink))
			auth.Get("/tickets/{id}/participants", srv.RequirePerm(authz.TicketsRead)(srv.handleListParticipants))
			auth.Post("/tickets/{id}/watch", srv.RequirePerm(authz.TicketsRead)(srv.handleWatch))
			auth.Delete("/tickets/{id}/watch", srv.RequirePerm(authz.TicketsRead)(srv.handleWatch))
			auth.Get("/tickets/{id}/attachments", srv.RequirePerm(authz.TicketsRead)(srv.handleListAttachments))
			auth.Post("/tickets/{id}/attachments", srv.RequirePerm(authz.TicketsRead)(srv.handleUploadAttachment))
			// DELETE only. GET used to call the same handler, and CSRF does not
			// cover GET, so fetching a link deleted it.
			auth.Delete("/ticket-links/{link}", srv.RequirePerm(authz.TicketsRead)(srv.handleRemoveLink))
			auth.Get("/attachments/{id}", srv.RequirePerm(authz.TicketsRead)(srv.handleDownloadAttachment))

			// Day 4: routing surface. The services re-check permissions themselves,
			// exactly like the ticket module.
			auth.Get("/groups", srv.RequirePerm(authz.RoutingRead)(srv.handleGroupsList))
			auth.Get("/groups/workload", srv.RequirePerm(authz.RoutingRead)(srv.handleGroupWorkload))
			auth.Get("/groups/{key}", srv.RequirePerm(authz.RoutingRead)(srv.handleGroupGet))
			auth.Post("/groups", srv.RequirePerm(authz.RoutingManage)(srv.handleGroupUpsert))
			auth.Put("/groups/{key}", srv.RequirePerm(authz.RoutingManage)(srv.handleGroupUpsert))

			auth.Get("/queues", srv.RequirePerm(authz.RoutingRead)(srv.handleQueuesList))
			auth.Post("/queues", srv.RequirePerm(authz.RoutingManage)(srv.handleQueueUpsert))
			auth.Put("/queues/{key}", srv.RequirePerm(authz.RoutingManage)(srv.handleQueueUpsert))
			auth.Delete("/queues/{id}", srv.RequirePerm(authz.RoutingManage)(srv.handleQueueDelete))

			// Day 14: on-call scheduling. Same permissions as the rulebook —
			// the rota is who works the queues the rulebook drives.
			auth.Get("/oncall/now", srv.RequirePerm(authz.RoutingRead)(srv.handleOncallNow))
			auth.Get("/oncall/shifts", srv.RequirePerm(authz.RoutingRead)(srv.handleOncallList))
			auth.Post("/oncall/shifts", srv.RequirePerm(authz.RoutingManage)(srv.handleOncallCreate))
			auth.Delete("/oncall/shifts/{id}", srv.RequirePerm(authz.RoutingManage)(srv.handleOncallDelete))
			auth.Post("/oncall/expand", srv.RequirePerm(authz.RoutingManage)(srv.handleOncallExpand))

			auth.Get("/routing-rules", srv.RequirePerm(authz.RoutingRead)(srv.handleRulesList))
			auth.Post("/routing-rules", srv.RequirePerm(authz.RoutingManage)(srv.handleRuleUpsert))
			auth.Put("/routing-rules/{key}", srv.RequirePerm(authz.RoutingManage)(srv.handleRuleUpsert))
			auth.Delete("/routing-rules/{id}", srv.RequirePerm(authz.RoutingManage)(srv.handleRuleDelete))
			auth.Post("/routing/simulate", srv.RequirePerm(authz.RoutingRead)(srv.handleRoutingSimulate))
			auth.Get("/tickets/{id}/explain", srv.RequirePerm(authz.TicketsRead)(srv.handleTicketExplain))
			auth.Get("/automations", srv.RequirePerm(authz.RoutingRead)(srv.handleAutomationsList))
			auth.Post("/automations", srv.RequirePerm(authz.RoutingManage)(srv.handleAutomationUpsert))
			auth.Delete("/automations/{id}", srv.RequirePerm(authz.RoutingManage)(srv.handleAutomationDelete))

			// Day 5: SLA surface — calendars, policies, per-ticket timers, report.
			auth.Get("/tickets/{id}/sla", srv.RequirePerm(authz.SLARead)(srv.handleTicketSLA))
			auth.Get("/tickets/{id}/rating", srv.RequirePerm(authz.TicketsRead)(srv.handleGetRating))
			auth.Post("/tickets/{id}/rating", srv.RequirePerm(authz.TicketsRead)(srv.handleRateTicket))
			auth.Get("/reports/summary", srv.RequirePerm(authz.TicketsReadAll)(srv.handleReportSummary))
			auth.Get("/reports/scorecards", srv.RequirePerm(authz.TicketsReadAll)(srv.handleReportScorecards))

			// Day 11: governance trail. Listing/export/verify all sit behind
			// audit:read (managers and up); appending happens only inside the
			// services whose actions it records.
			if srv.Audit != nil {
				auth.Get("/audit", srv.RequirePerm(authz.AuditRead)(srv.handleAuditList))
				auth.Get("/audit/export", srv.RequirePerm(authz.AuditRead)(srv.handleAuditExport))
				auth.Post("/audit/verify", srv.RequirePerm(authz.AuditRead)(srv.handleAuditVerify))
			}
			auth.Get("/sla/policies", srv.RequirePerm(authz.SLARead)(srv.handleSLAPoliciesList))
			auth.Put("/sla/policies/{name}", srv.RequirePerm(authz.SLAConfig)(srv.handleSLAPolicyUpsert))
			auth.Delete("/sla/policies/{id}", srv.RequirePerm(authz.SLAConfig)(srv.handleSLAPolicyDelete))
			auth.Get("/sla/calendars", srv.RequirePerm(authz.SLARead)(srv.handleSLACalendarsList))
			auth.Put("/sla/calendars/{name}", srv.RequirePerm(authz.SLAConfig)(srv.handleSLACalendarUpsert))
			auth.Delete("/sla/calendars/{id}", srv.RequirePerm(authz.SLAConfig)(srv.handleSLACalendarDelete))
			auth.Post("/sla/recalc", srv.RequirePerm(authz.SLAConfig)(srv.handleSLARecalc))
			auth.Get("/sla/report", srv.RequirePerm(authz.SLARead)(srv.handleSLAReport))
			auth.Get("/sla/timers", srv.RequirePerm(authz.SLARead)(srv.handleSLATimers))

			// Day 6: CMDB — registry, graph, blast radius, services, windows, assets.
			auth.Get("/cmdb/types", srv.RequirePerm(authz.CMDBRead)(srv.handleCITypesList))
			auth.Put("/cmdb/types/{name}", srv.RequirePerm(authz.CMDBWrite)(srv.handleCITypeUpsert))
			auth.Delete("/cmdb/types/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleCITypeDelete))

			auth.Get("/cmdb/cis", srv.RequirePerm(authz.CMDBRead)(srv.handleCISearch))
			auth.Post("/cmdb/cis", srv.RequirePerm(authz.CMDBWrite)(srv.handleCICreate))
			auth.Get("/cmdb/cis/{ref}", srv.RequirePerm(authz.CMDBRead)(srv.handleCIGet))
			auth.Patch("/cmdb/cis/{ref}", srv.RequirePerm(authz.CMDBWrite)(srv.handleCIUpdate))
			auth.Delete("/cmdb/cis/{ref}", srv.RequirePerm(authz.CMDBWrite)(srv.handleCIDelete))
			auth.Post("/cmdb/cis/{ref}/merge", srv.RequirePerm(authz.CMDBWrite)(srv.handleCIMerge))
			auth.Get("/cmdb/cis/{ref}/relationships", srv.RequirePerm(authz.CMDBRead)(srv.handleCIRelationships))
			auth.Get("/cmdb/cis/{ref}/windows", srv.RequirePerm(authz.CMDBRead)(srv.handleCIActiveWindows))
			auth.Get("/cmdb/cis/{ref}/tickets", srv.RequirePerm(authz.CMDBRead)(srv.handleCITickets))

			auth.Post("/cmdb/relationships", srv.RequirePerm(authz.CMDBWrite)(srv.handleRelationshipAdd))
			auth.Delete("/cmdb/relationships/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleRelationshipDelete))
			auth.Get("/cmdb/impact/{ref}", srv.RequirePerm(authz.CMDBRead)(srv.handleCIImpact))
			auth.Get("/cmdb/graph", srv.RequirePerm(authz.CMDBRead)(srv.handleCMDBGraph))

			auth.Get("/cmdb/services", srv.RequirePerm(authz.CMDBRead)(srv.handleServicesList))
			auth.Put("/cmdb/services/{name}", srv.RequirePerm(authz.CMDBWrite)(srv.handleServiceUpsert))
			auth.Delete("/cmdb/services/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleServiceDelete))

			auth.Get("/cmdb/windows", srv.RequirePerm(authz.CMDBRead)(srv.handleWindowsList))
			auth.Put("/cmdb/windows/{name}", srv.RequirePerm(authz.CMDBWrite)(srv.handleWindowUpsert))
			auth.Delete("/cmdb/windows/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleWindowDelete))

			auth.Get("/cmdb/assets", srv.RequirePerm(authz.CMDBRead)(srv.handleAssetsSearch))
			auth.Put("/cmdb/assets/{tag}", srv.RequirePerm(authz.CMDBWrite)(srv.handleAssetUpsert))
			auth.Delete("/cmdb/assets/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleAssetDelete))
			auth.Post("/cmdb/assets/{tag}/checkout", srv.RequirePerm(authz.CMDBWrite)(srv.handleAssetCheckout))
			auth.Post("/cmdb/assets/{tag}/checkin", srv.RequirePerm(authz.CMDBWrite)(srv.handleAssetCheckin))
			auth.Get("/cmdb/assets/{tag}/custody", srv.RequirePerm(authz.CMDBRead)(srv.handleAssetCustodyList))
			auth.Get("/cmdb/contracts", srv.RequirePerm(authz.CMDBRead)(srv.handleContractsList))
			auth.Put("/cmdb/contracts/{number}", srv.RequirePerm(authz.CMDBWrite)(srv.handleContractUpsert))
			auth.Delete("/cmdb/contracts/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleContractDelete))
			auth.Get("/cmdb/licenses", srv.RequirePerm(authz.CMDBRead)(srv.handleLicensesList))
			auth.Put("/cmdb/licenses/{name}", srv.RequirePerm(authz.CMDBWrite)(srv.handleLicenseUpsert))
			auth.Delete("/cmdb/licenses/{id}", srv.RequirePerm(authz.CMDBWrite)(srv.handleLicenseDelete))

			// Discovery agents (cmdb:sync scoped tokens) + reconciliation report.
			auth.Post("/discovery/inventory", srv.RequirePerm(authz.CMDBSync)(srv.handleDiscoveryInventory))
			auth.Get("/discovery/reconciliation", srv.RequirePerm(authz.CMDBSync)(srv.handleDiscoveryReconciliation))

			// Ticket ↔ CI.
			auth.Get("/tickets/{id}/cis", srv.RequirePerm(authz.TicketsRead)(srv.handleTicketCIsList))
			auth.Post("/tickets/{id}/cis", srv.RequirePerm(authz.CMDBWrite)(srv.handleTicketCILink))
			auth.Delete("/tickets/{id}/cis/{ciref}", srv.RequirePerm(authz.CMDBWrite)(srv.handleTicketCIUnlink))

			// Day 7: change management + the generic approval engine.
			auth.Post("/changes", srv.RequirePerm(authz.ChangeCreate)(srv.handleChangeCreate))
			auth.Get("/changes", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeSearch))
			auth.Get("/changes/{ref}", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeGet))
			auth.Patch("/changes/{ref}", srv.RequirePerm(authz.ChangeCreate)(srv.handleChangeUpdate))
			auth.Delete("/changes/{ref}", srv.RequirePerm(authz.ChangeCreate)(srv.handleChangeDelete))
			auth.Post("/changes/{ref}/transition", srv.RequirePerm(authz.ChangeCreate)(srv.handleChangeTransition))
			auth.Post("/changes/{ref}/submit", srv.RequirePerm(authz.ChangeCreate)(srv.handleChangeSubmit))
			auth.Get("/changes/{ref}/approvals", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeApprovals))
			auth.Post("/changes/{ref}/approve", srv.RequirePerm(authz.ChangeRead)(srv.decisionFor(true)))
			auth.Post("/changes/{ref}/reject", srv.RequirePerm(authz.ChangeRead)(srv.decisionFor(false)))
			auth.Get("/changes/{ref}/conflicts", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeConflicts))
			auth.Get("/changes/{ref}/cis", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeCIs))
			auth.Get("/changes/{ref}/audit", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeAudit))

			// Day 14: problem management + major incidents. The services
			// re-check authz internally (single authorization path — MCP
			// shares it); these route guards are the fast, uniform gate.
			auth.Post("/problems", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemCreate))
			auth.Get("/problems", srv.RequirePerm(authz.ProblemRead)(srv.handleProblemSearch))
			auth.Get("/problems/{ref}", srv.RequirePerm(authz.ProblemRead)(srv.handleProblemGet))
			auth.Patch("/problems/{ref}", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemUpdate))
			auth.Post("/problems/{ref}/transitions", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemTransition))
			auth.Post("/problems/{ref}/whys", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemWhy))
			auth.Put("/problems/{ref}/fishbone", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemFishbone))
			auth.Post("/problems/{ref}/tickets", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemLink))
			auth.Delete("/problems/{ref}/tickets/{ticketRef}", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemUnlink))
			auth.Put("/problems/{ref}/known-error", srv.RequirePerm(authz.ProblemWrite)(srv.handleProblemKnownError))

			auth.Post("/incidents", srv.RequirePerm(authz.IncidentManage)(srv.handleIncidentDeclare))
			auth.Get("/incidents", srv.RequirePerm(authz.ProblemRead)(srv.handleIncidentList))
			auth.Get("/incidents/{ref}", srv.RequirePerm(authz.ProblemRead)(srv.handleIncidentGet))
			auth.Post("/incidents/{ref}/comms", srv.RequirePerm(authz.IncidentManage)(srv.handleIncidentComm))
			auth.Post("/incidents/{ref}/resolve", srv.RequirePerm(authz.IncidentManage)(srv.handleIncidentResolve))
			auth.Post("/incidents/{ref}/pir", srv.RequirePerm(authz.IncidentManage)(srv.handleIncidentPIR))
			auth.Post("/incidents/{ref}/affected", srv.RequirePerm(authz.TicketsRead)(srv.handleIncidentAffected))
			auth.Get("/portal/status", srv.RequirePerm(authz.TicketsRead)(srv.handlePortalStatus))
			auth.Get("/alerts", srv.RequirePerm(authz.ProblemRead)(srv.handleAlertsList))
			auth.Post("/alerts/ingest", srv.RequirePerm(authz.ProblemWrite)(srv.handleAlertIngest))
			// /alerts/webhook is the canonical webhook path; /alerts/ingest is the original alias.
			auth.Post("/alerts/webhook", srv.RequirePerm(authz.ProblemWrite)(srv.handleAlertIngest))
			auth.Post("/alerts/{id}/acknowledge", srv.RequirePerm(authz.ProblemWrite)(srv.handleAlertAcknowledge))

			// Day 8: request catalog. Browsing/ordering is requester-facing
			// (every role has catalog:read+order); the catalogue itself is staff.
			auth.Get("/catalog", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogBrowse))
			auth.Put("/catalog/categories/{name}", srv.RequirePerm(authz.CatalogManage)(srv.handleCatalogCategoryUpsert))
			auth.Delete("/catalog/categories/{name}", srv.RequirePerm(authz.CatalogManage)(srv.handleCatalogCategoryDelete))
			auth.Put("/catalog/items/{name}", srv.RequirePerm(authz.CatalogManage)(srv.handleCatalogItemUpsert))
			auth.Delete("/catalog/items/{name}", srv.RequirePerm(authz.CatalogManage)(srv.handleCatalogItemDelete))
			auth.Post("/catalog/orders", srv.RequirePerm(authz.CatalogOrder)(srv.handleCatalogOrder))
			auth.Get("/catalog/orders", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogOrderSearch))
			auth.Get("/catalog/orders/{ref}", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogOrderGet))
			auth.Get("/catalog/orders/{ref}/audit", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogOrderAudit))
			auth.Post("/catalog/orders/{ref}/approve", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogDecision(true)))
			auth.Post("/catalog/orders/{ref}/reject", srv.RequirePerm(authz.CatalogRead)(srv.handleCatalogDecision(false)))
			auth.Post("/catalog/orders/{ref}/cancel", srv.RequirePerm(authz.CatalogOrder)(srv.handleCatalogOrderCancel))

			// Day 8: knowledge base.
			auth.Get("/kb/spaces", srv.RequirePerm(authz.KBRead)(srv.handleKBSpaces))
			auth.Put("/kb/spaces/{name}", srv.RequirePerm(authz.KBWrite)(srv.handleKBSpaceUpsert))
			auth.Get("/kb/articles", srv.RequirePerm(authz.KBRead)(srv.handleKBArticleSearch))
			auth.Post("/kb/articles", srv.RequirePerm(authz.KBWrite)(srv.handleKBArticleCreate))
			auth.Get("/kb/articles/{ref}", srv.RequirePerm(authz.KBRead)(srv.handleKBArticleGet))
			auth.Patch("/kb/articles/{ref}", srv.RequirePerm(authz.KBWrite)(srv.handleKBArticleUpdate))
			auth.Post("/kb/articles/{ref}/transition", srv.RequirePerm(authz.KBWrite)(srv.handleKBArticleTransition))
			auth.Get("/kb/articles/{ref}/versions", srv.RequirePerm(authz.KBRead)(srv.handleKBArticleVersions))
			auth.Post("/kb/articles/{ref}/vote", srv.RequirePerm(authz.KBRead)(srv.handleKBArticleVote))
			auth.Get("/kb/dead-links", srv.RequirePerm(authz.KBWrite)(srv.handleKBDeadLinks))
			auth.Get("/kb/suggest", srv.RequirePerm(authz.KBRead)(srv.handleKBSuggest))

			// Day 8: AI assist (keyword fallbacks make these always available).
			auth.Get("/ai/status", srv.handleAIStatus)
			auth.Get("/ai/triage/{ref}", srv.RequirePerm(authz.TicketsRead)(srv.handleAITriage))
			auth.Get("/ai/similar/{ref}", srv.RequirePerm(authz.TicketsRead)(srv.handleAISimilar))
			auth.Get("/ai/summary/{ref}", srv.RequirePerm(authz.TicketsRead)(srv.handleAISummary))
			auth.Get("/ai/articles", srv.RequirePerm(authz.KBRead)(srv.handleAISearchArticles))
			auth.Get("/approvals/pending", srv.handleApprovalsPending)

			auth.Get("/change-models", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeModelsList))
			auth.Put("/change-models/{name}", srv.RequirePerm(authz.ChangeApprove)(srv.handleChangeModelUpsert))
			auth.Delete("/change-models/{id}", srv.RequirePerm(authz.ChangeApprove)(srv.handleChangeModelDelete))
			auth.Get("/releases", srv.RequirePerm(authz.ChangeRead)(srv.handleReleasesList))
			auth.Put("/releases/{name}", srv.RequirePerm(authz.ChangeApprove)(srv.handleReleaseUpsert))
			auth.Delete("/releases/{id}", srv.RequirePerm(authz.ChangeApprove)(srv.handleReleaseDelete))
			auth.Get("/change-freezes", srv.RequirePerm(authz.ChangeRead)(srv.handleChangeFreezesList))
			auth.Post("/change-freezes", srv.RequirePerm(authz.ChangeApprove)(srv.handleChangeFreezeUpsert))
			auth.Delete("/change-freezes/{id}", srv.RequirePerm(authz.ChangeApprove)(srv.handleChangeFreezeDelete))

			auth.Get("/webhooks", srv.RequirePerm(authz.RoutingManage)(srv.handleWebhooksList))
			auth.Get("/email/ingestions", srv.RequirePerm(authz.TicketsReadAll)(srv.handleEmailIngestions))
			auth.Post("/imports/users", srv.RequirePerm(authz.UserInvite)(srv.handleImportUsers))
			auth.Post("/imports/tickets", srv.RequirePerm(authz.TicketsCreate)(srv.handleImportTickets))
			auth.Get("/export/tenant", srv.RequirePerm(authz.TenantExport)(srv.handleTenantExport))
			auth.Get("/onboarding/status", srv.RequirePerm(authz.UserInvite)(srv.handleOnboardingStatus))
			auth.Post("/webhooks", srv.RequirePerm(authz.RoutingManage)(srv.handleWebhookUpsert))
			auth.Put("/webhooks/{key}", srv.RequirePerm(authz.RoutingManage)(srv.handleWebhookUpsert))
			auth.Delete("/webhooks/{id}", srv.RequirePerm(authz.RoutingManage)(srv.handleWebhookDelete))

			// Own inbox: open to every signed-in user (the service scopes it to them).
			auth.Get("/notifications", srv.handleInbox)
			// Feature flags: state is readable by any signed-in caller (the
			// UI needs it to hide what is off); toggling is owner-level.
			auth.Get("/features", srv.handleFeaturesList)
			auth.Put("/features/{key}", srv.RequirePerm(authz.FeatureManage)(srv.handleFeatureSet))
			auth.Post("/notifications/read-all", srv.handleInboxMarkAll)
			auth.Post("/notifications/{id}/read", srv.handleInboxMarkRead)
			auth.Get("/notifications/prefs", srv.handlePrefsGet)
			auth.Put("/notifications/prefs", srv.handlePrefsSet)
			auth.Get("/events/stream", srv.handleEventStream)
		})
	})

	// Anything else is a 404 in the problem+json shape.
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		writeProblem(w, req, http.StatusNotFound, "not_found", "no route matches "+req.Method+" "+req.URL.Path)
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		writeProblem(w, req, http.StatusMethodNotAllowed, "method_not_allowed", req.Method+" is not allowed on "+req.URL.Path)
	})

	return r
}
