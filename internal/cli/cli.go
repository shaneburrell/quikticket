// Package cli implements the quikticket subcommand dispatch.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/emailin"
	exportsvc "github.com/shaneburrell/quikticket/internal/export"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/httpapi"
	"github.com/shaneburrell/quikticket/internal/imports"
	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/logging"
	"github.com/shaneburrell/quikticket/internal/mcpsrv"
	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/onboarding"
	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/reports"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/seed"
	"github.com/shaneburrell/quikticket/internal/sla"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
	"github.com/shaneburrell/quikticket/internal/version"
	"github.com/shaneburrell/quikticket/internal/worker"
)

// Run dispatches to a subcommand.
func Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		usage(os.Stdout)
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "serve":
		return serve(ctx, rest)
	case "worker":
		return runWorker(ctx, rest)
	case "mcp":
		return runMCP(ctx, rest)
	case "migrate":
		return runMigrate(ctx, rest)
	case "seed":
		return runSeed(ctx, rest)
	case "tenant":
		return runTenant(ctx, rest)
	case "doctor":
		return runDoctor(ctx, rest)
	case "probe":
		return runProbe(ctx, rest)
	case "sla":
		return runSLA(ctx, rest)
	case "ai":
		return runAI(ctx, rest)
	case "token":
		return errors.New("token management lands on Day 2 (sessions and API tokens); until then use the seeded users")
	case "version", "-v", "--version":
		fmt.Println(version.Report())
		return nil
	case "help", "-h", "--help":
		usage(os.Stdout)
		return nil
	default:
		usage(os.Stderr)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func usage(w *os.File) {
	fmt.Fprint(w, `quikticket - AI-first ITSM

Usage:
  quikticket serve [--seed] [--migrate=true]   run the API, MCP endpoint and worker
  quikticket worker                            run background jobs only
  quikticket mcp [--stdio]                     serve MCP (stdio for desktop clients)
  quikticket migrate [up|down|status|version]  apply embedded migrations
  quikticket seed                              create/renew the demo tenant and users
  quikticket tenant create ...                 provision a new tenant (operator action)
  quikticket doctor                            report configuration and connectivity
  quikticket version                           print build information

All configuration is via QUIK_* environment variables (see .env.example).
`)
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	withSeed := fs.Bool("seed", false, "seed demo data after migrating")
	migrate := fs.Bool("migrate", true, "run migrations on startup")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	logger.Info(version.Report(), "env", cfg.Env, "addr", cfg.HTTPAddr)

	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Wait(ctx, pool); err != nil {
		return err
	}
	if cfg.AutoMigrate && *migrate {
		if err := db.Migrate(ctx, cfg, "up"); err != nil {
			return err
		}
		logger.Info("migrations applied")
	}
	if *withSeed {
		if err := seed.Run(ctx, pool, cfg, logger); err != nil {
			return err
		}
	}

	metrics := httpapi.NewMetrics()
	auth := authn.NewService(cfg, pool, logger)
	core := newCoreServices(cfg, pool, logger)
	ticketSvc := core.tickets
	routingSvc := core.routing
	slaSvc := core.sla
	auditSvc := core.audit
	cmdbSvc := cmdb.New(cfg, pool, logger)
	changeSvc := change.New(cfg, pool, logger)
	problemSvc := problem.New(cfg, pool, logger)
	problemSvc.SetTickets(ticketSvc)
	oncallSvc := oncall.New(cfg, pool, logger, routingSvc)
	aiSvc := ai.New(cfg, pool, logger)
	featuresSvc := features.New(pool)
	aiSvc.SetGate(featuresSvc) // per-tenant ai_suggestions flag, enforced at the service
	kbSvc := kb.New(cfg, pool, logger)
	kbSvc.SetAI(aiSvc)
	catalogSvc := catalog.New(cfg, pool, logger, ticketSvc, changeSvc)
	notifySvc := notify.New(cfg, pool, logger)
	notifySvc.WithAudit(auditSvc)
	aiSvc.SetTickets(ticketSvc)
	srv := &httpapi.Server{
		Cfg: cfg, Pool: pool, Logger: logger, Reg: metrics.Registry,
		Metrics: metrics, Auth: auth, Tickets: ticketSvc,
		Routing: routingSvc, Notify: notifySvc, SLA: slaSvc, CMDB: cmdbSvc, Change: changeSvc,
		Problem: problemSvc, Oncall: oncallSvc, EmailIn: emailin.New(cfg, pool, logger, ticketSvc),
		Imports:    imports.New(cfg, pool, ticketSvc),
		Export:     exportsvc.New(pool, nil),
		Onboarding: onboarding.New(pool),
		Features:   featuresSvc,
		Catalog:    catalogSvc, KB: kbSvc, AI: aiSvc, Reports: reports.New(cfg, pool, logger),
		Audit: auditSvc,
	}
	handler := httpapi.NewRouter(srv)

	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout and WriteTimeout stay 0. A non-zero write deadline
		// kills SSE and MCP streams at 60s; the header timeout still bounds
		// slow clients that never finish the request line.
		ReadTimeout:  0,
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	errCh := make(chan error, 3)
	go func() {
		logger.Info("http listening", "addr", cfg.HTTPAddr, "public_url", cfg.PublicURL)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metrics.Handler())
		ms := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			logger.Info("metrics listening", "addr", cfg.MetricsAddr)
			if err := ms.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
		defer ms.Close()
	}

	var workerDone chan struct{}
	if cfg.Worker.Enabled {
		workerDone = make(chan struct{})
		w := worker.New(cfg, pool, logger)
		installWorkerJobs(w, serveWorkerJobList(cfg, pool, logger, core))
		go func() {
			defer close(workerDone)
			if err := w.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- fmt.Errorf("worker: %w", err)
			}
		}()
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	drainFor := cfg.Worker.DrainTimeout + cfg.Worker.JobTimeout
	if drainFor <= 0 {
		drainFor = 90 * time.Second
	}

	select {
	case err := <-errCh:
		_ = httpSrv.Shutdown(shutdownCtx)
		waitWorker(workerDone, drainFor)
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining")
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown failed", "err", err)
			waitWorker(workerDone, drainFor)
			return err
		}
		waitWorker(workerDone, drainFor)
		logger.Info("stopped cleanly")
		return nil
	}
}

// waitWorker blocks until the in-process worker finishes its drain, or until
// d elapses. The pool must stay open for that whole window.
func waitWorker(done <-chan struct{}, d time.Duration) {
	if done == nil {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func runWorker(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Wait(ctx, pool); err != nil {
		return err
	}
	w := worker.New(cfg, pool, logger)
	core := newCoreServices(cfg, pool, logger)
	installWorkerJobs(w, commandWorkerJobList(cfg, pool, logger, core))
	return w.Run(ctx)
}

type scheduledJob struct {
	name    string
	run     func(context.Context) error
	every   time.Duration
	timeout time.Duration
	lane    worker.Lane
}

// coreServices is the ticket stack shared by HTTP and the worker. Email and
// alert-driven creates go through this service, so both processes install
// the router, SLA hook, and audit trail before any job runs.
type coreServices struct {
	tickets *tickets.Service
	routing *routing.Service
	sla     *sla.Service
	audit   *audit.Service
}

func newCoreServices(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) coreServices {
	c := coreServices{
		tickets: tickets.New(cfg, pool, logger),
		routing: routing.New(cfg, pool, logger),
		sla:     sla.New(cfg, pool, logger, nil),
		audit:   audit.New(cfg, pool, logger),
	}
	c.tickets.SetRouter(c.routing)
	c.tickets.SetSLA(c.sla)
	c.tickets.WithAudit(c.audit)
	c.sla.WithAudit(c.audit)
	return c
}

// serveWorkerJobList and commandWorkerJobList name the two entrypoint seams
// explicitly so parity is regression-testable. Both delegate to the same
// construction path; a process holding the shared advisory lock must always
// run the same work regardless of which command started it.
func serveWorkerJobList(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, core coreServices) []scheduledJob {
	return buildWorkerJobList(cfg, pool, logger, core)
}

func commandWorkerJobList(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, core coreServices) []scheduledJob {
	return buildWorkerJobList(cfg, pool, logger, core)
}

func buildWorkerJobList(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, core coreServices) []scheduledJob {
	consumer := notify.NewConsumer(cfg, pool, logger)
	changeSvc := change.New(cfg, pool, logger)
	aiSvc := ai.New(cfg, pool, logger)
	jobs := []scheduledJob{
		{name: "notify.consume", run: consumer.ConsumeOnce},
		{name: "notify.deliver", run: consumer.DeliverOnce, lane: worker.LaneDelivery},
		{name: "sla.tick", run: core.sla.TickOnce},
		{name: "change.tick", run: changeSvc.TickOnce},
		{name: "automations.tick", run: core.routing.RunScheduledAutomations, every: time.Hour},
		{name: "ai.embed", run: aiSvc.EmbedOnce},
	}
	if cfg.EmailIn.Enabled {
		// The mailbox sweep runs under the worker's leadership lock, so
		// exactly one replica ever reads the inbox; it self-throttles to
		// QUIK_EMAILIN_POLL_INTERVAL. Its own loop means a stuck IMAP
		// server cannot stop the SLA tick.
		emailSvc := emailin.New(cfg, pool, logger, core.tickets)
		jobs = append(jobs, scheduledJob{name: "emailin.poll", run: emailSvc.PollOnce, lane: worker.LaneIMAP})
	}
	jobs = append(jobs,
		scheduledJob{name: "idempotency.prune", every: time.Hour, run: func(ctx context.Context) error {
			_, err := repo.NewHardening(pool).IdempotencyPrune(ctx, cfg.Retention.Idempotency)
			return err
		}},
		scheduledJob{name: "audit.purge", every: time.Hour, run: func(ctx context.Context) error {
			_, err := core.audit.Purge(ctx)
			return err
		}},
		scheduledJob{name: "retention.sweep", every: time.Hour, run: func(ctx context.Context) error {
			return repo.NewRetention(pool).Sweep(ctx, retentionPolicy(cfg))
		}},
	)
	return jobs
}

func retentionPolicy(cfg *config.Config) repo.RetentionPolicy {
	return repo.RetentionPolicy{
		Batch:                  cfg.Retention.Batch,
		Outbox:                 cfg.Retention.Outbox,
		Notifications:          cfg.Retention.Notifications,
		NotificationDeliveries: cfg.Retention.NotificationDeliveries,
		WebhookDeliveries:      cfg.Retention.WebhookDeliveries,
		Sessions:               cfg.Retention.Sessions,
		MCPToolCalls:           cfg.Retention.MCPToolCalls,
		RuleExecutions:         cfg.Retention.RuleExecutions,
		AutomationRuns:         cfg.Retention.AutomationRuns,
		KBViews:                cfg.Retention.KBViews,
		EmailIngestions:        cfg.Retention.EmailIngestions,
	}
}

func installWorkerJobs(w *worker.Worker, jobs []scheduledJob) {
	for _, job := range jobs {
		w.Add(worker.Job{
			Name:    job.name,
			Run:     job.run,
			Every:   job.every,
			Timeout: job.timeout,
			Lane:    job.lane,
		})
	}
}

func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	stdio := fs.Bool("stdio", false, "serve over stdin/stdout for desktop MCP clients")
	token := fs.String("token", os.Getenv("QUIK_MCP_TOKEN"), "API token used as the desktop client identity")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if !*stdio {
		return errors.New("the MCP HTTP transport is mounted by `quikticket serve` at /mcp; pass --stdio to serve over stdio")
	}
	// stdout carries JSON-RPC, so logs must not pollute it.
	cfg.LogFormat = "json"
	cfg.LogLevel = "error"
	logger := logging.New(cfg)

	deps := mcpsrv.Deps{Logger: logger, Cfg: cfg}
	if strings.TrimSpace(*token) != "" {
		pool, err := db.Open(ctx, cfg)
		if err != nil {
			return err
		}
		defer pool.Close()
		if err := db.Wait(ctx, pool); err != nil {
			return err
		}
		auth := authn.NewService(cfg, pool, logger)
		actor, _, err := auth.ActorFromToken(ctx, *token)
		if err != nil {
			return fmt.Errorf("mcp: token rejected: %w", err)
		}
		custom, err := repo.NewIdentity(pool).RolePermissions(ctx, actor.TenantID, actor.Role)
		if err != nil {
			return fmt.Errorf("mcp: load role permissions: %w", err)
		}
		grant := authz.GrantFor(actor, custom)
		deps = mcpsrv.NewDeps(cfg, pool, logger)
		deps.StaticIdentity = &mcpsrv.Identity{Actor: actor, Grant: grant}
		logger.Info("mcp stdio identity resolved", "user", actor.Email, "tenant", actor.Tenant, "role", actor.Role)
	} else {
		logger.Warn("mcp stdio running without an identity; tools that need one will refuse")
	}
	return mcpsrv.NewStdio(ctx, deps)
}

// runAI is the admin surface for the AI layer: `quikticket ai ingest`
// backfills embeddings for tickets and published KB articles (no-op without a
// configured provider, which is a supported permanent state).
func runAI(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "ingest" {
		return fmt.Errorf("usage: quikticket ai ingest")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	svc := ai.New(cfg, pool, logger)
	if !svc.Available() {
		fmt.Println("ai: no provider configured (QUIK_LLM_BASE_URL/QUIK_LLM_API_KEY) — keyword engines active, nothing to ingest")
		return nil
	}
	stats, err := svc.Ingest(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("ai ingest: %d tenants, %d tickets, %d articles embedded (%s)\n",
		stats["tenants"], stats["tickets"], stats["articles"], svc.EmbedModel())
	return nil
}

// runSLA is the admin surface for the SLA engine: `quikticket sla recompute
// [--tenant slug]` rebuilds open tickets' timers from the current policy set.
func runSLA(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "recompute" {
		return errors.New("usage: quikticket sla recompute [--tenant <slug>]")
	}
	fs := flag.NewFlagSet("sla recompute", flag.ContinueOnError)
	slug := fs.String("tenant", "", "tenant slug (default: the only tenant)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Wait(ctx, pool); err != nil {
		return err
	}

	var tenantID, tenantSlug, adminID, adminEmail string
	q := "SELECT t.id, t.slug FROM tenants t WHERE $1 = '' OR t.slug = $1 ORDER BY t.created_at LIMIT 1"
	if err := pool.QueryRow(ctx, q, *slug).Scan(&tenantID, &tenantSlug); err != nil {
		return fmt.Errorf("sla: tenant not found: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT u.id, u.email FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND m.role = 'admin' ORDER BY u.created_at LIMIT 1`, tenantID).
		Scan(&adminID, &adminEmail); err != nil {
		return fmt.Errorf("sla: no admin user to act as: %w", err)
	}
	admin := tenant.Actor{UserID: adminID, TenantID: tenantID, Role: tenant.RoleAdmin,
		Email: adminEmail, Name: "SLA Recompute", Via: "cli"}
	ctx = tenant.WithActor(ctx, admin)
	ctx = authz.WithGrant(ctx, authz.GrantFor(admin, nil))
	ctx = db.WithTenant(ctx, tenantID)

	svc := sla.New(cfg, pool, logger, nil)
	n, err := svc.Recalc(ctx)
	if err != nil {
		return err
	}
	logger.Info("sla recompute complete", "tenant", tenantSlug, "tickets", n)
	return nil
}

func runMigrate(ctx context.Context, args []string) error {
	cmd := "up"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "up", "down", "status", "version":
	default:
		return fmt.Errorf("unknown migrate command %q (want up|down|status|version)", cmd)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	if err := db.Migrate(ctx, cfg, cmd); err != nil {
		return err
	}
	logger.Info("migrate ok", "command", cmd)
	return nil
}

func runSeed(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg)
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	return seed.Run(ctx, pool, cfg, logger)
}

func runDoctor(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	fmt.Printf("config              ok (env=%s addr=%s)\n", cfg.Env, cfg.HTTPAddr)

	logger := logging.New(cfg)
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer pool.Close()
	if err := db.Wait(ctx, pool); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	fmt.Println("database            reachable")

	names, err := db.MigrationNames()
	if err != nil {
		return err
	}
	fmt.Printf("migrations embedded %d (%s..%s)\n", len(names), first(names), last(names))

	stats, err := repo.BootStats(ctx, pool)
	if err != nil {
		return fmt.Errorf("stats: %w", err)
	}
	fmt.Printf("postgres            %s\n", stats.Postgres)
	fmt.Printf("data                tenants=%d users=%d memberships=%d seeded=%t\n",
		stats.Tenants, stats.Users, stats.Memberships, stats.Seeded)
	if len(cfg.Security.TrustedProxies) == 0 {
		fmt.Println("hint                set QUIK_TRUSTED_PROXIES behind an ingress to record real client IPs")
	}
	if !cfg.MCP.RequireToken && cfg.Env == "prod" {
		fmt.Println("warning             MCP endpoint allows anonymous callers in prod")
	}
	if strings.Contains(cfg.DatabaseURL, "postgres:postgres") {
		fmt.Println("hint                compose default credentials are fine locally, never for a shared system")
	}
	logger.Debug("doctor complete")
	return nil
}

func first(s []string) string {
	if len(s) == 0 {
		return "-"
	}
	return s[0]
}

func last(s []string) string {
	if len(s) == 0 {
		return "-"
	}
	return s[len(s)-1]
}

// runProbe is the container healthcheck. Distroless images have no shell or curl, so
// the binary probes itself over loopback and exits non-zero when not ready.
func runProbe(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	hostPort := cfg.HTTPAddr
	if hostPort == "" {
		hostPort = ":8080"
	}
	host := "127.0.0.1"
	if i := strings.LastIndex(hostPort, ":"); i > 0 {
		if h := hostPort[:i]; h != "" {
			host = h
		}
		hostPort = host + hostPort[i:]
	} else {
		hostPort = host + hostPort
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostPort+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe: /readyz returned %d", resp.StatusCode)
	}
	fmt.Println("ok")
	return nil
}
