// Package config loads runtime configuration from the environment.
//
// Every setting is a QUIK_* variable so the same binary runs unchanged in Docker
// Compose and Kubernetes. Secrets are never read from files or flags.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the fully resolved application configuration.
type Config struct {
	Env              string // dev | staging | prod
	LogLevel         string // debug | info | warn | error
	LogFormat        string // json | text
	HTTPAddr         string
	PublicURL        string
	MetricsAddr      string
	DatabaseURL      string
	DBMaxConns       int32
	StatementTimeout time.Duration
	IdleInTxTimeout  time.Duration
	AutoMigrate      bool
	SessionSecret    string
	Worker           struct {
		Enabled      bool
		Interval     time.Duration
		BatchSize    int
		JobTimeout   time.Duration
		DrainTimeout time.Duration
	}
	Bootstrap struct {
		TenantSlug        string
		TenantName        string
		AdminEmail        string
		AdminPassword     string
		AgentEmail        string
		AgentPassword     string
		RequesterEmail    string
		RequesterPassword string
		// BreakGlass is QUIK_SEED_BREAK_GLASS. seed.Run still refuses the
		// default bootstrap passwords when this is set.
		BreakGlass bool
	}
	// MCP controls the Model Context Protocol endpoint.
	MCP struct {
		Enabled         bool
		RequireToken    bool
		MaxReqSizeBytes int64
		// CallsPerSecond/CallBurst meter each authenticated principal's tool
		// calls (0 disables). MCP clients retry aggressively by nature, so the
		// budget is deliberately wider than the REST one.
		CallsPerSecond float64
		CallBurst      int
	}
	// Rate limiting for the REST surface: one bucket per caller (token id,
	// else session user, else client IP) plus a looser bucket per IP.
	Rate struct {
		RequestsPerSecond float64
		Burst             int
		IPPerSecond       float64
		IPBurst           int
		// MaxBodyBytes caps every request body, including multipart uploads
		// (which must not be slurped into memory by an unbounded read).
		MaxBodyBytes int64
	}
	// Security controls cookie/CSRF behaviour.
	Security struct {
		CookieSecure   bool
		CookieDomain   string
		TrustedProxies []string
		AllowedOrigins []string
		LockoutMinutes int
		SessionHours   int
	}
	// Storage holds attachments: local filesystem in compose, S3 in Kubernetes.
	Storage struct {
		Driver string // local | s3
		Dir    string
		S3     struct {
			Bucket, Region, Endpoint, AccessKey, SecretKey, Prefix string
			UsePathStyle                                           bool
		}
	}
	// LLM is the optional AI provider used for search/triage features.
	LLM struct {
		BaseURL, APIKey, Model, EmbedModel string
		Enabled                            bool
		// EmbedPerTick caps how many ticket and article vectors one tenant
		// embeds on a single worker pass. RequestsPerHour caps provider
		// calls (embed and triage) for that tenant.
		EmbedPerTick    int
		RequestsPerHour int
	}
	// SMTP sends notification email. With an empty host the worker records email
	// deliveries as "skipped", which keeps local development honest without a server.
	SMTP struct {
		Host     string
		Port     int
		Username string
		Password string
		From     string
		// EHLOHost is the name announced in EHLO. Empty falls back to a
		// non-localhost label; the string "localhost" is never sent.
		EHLOHost string
		// AllowPlaintext permits SMTP without STARTTLS. Honored only when
		// Env is dev; Load records the flag and NewMailer applies the gate.
		AllowPlaintext bool
	}
	// Notify shapes fan-out behaviour.
	Notify struct {
		BaseURL string // public base used for links inside emails
		// DigestHour is the UTC hour the daily email digest goes out (8am).
		DigestHour int
		// AllowPrivateWebhooks lets outbound webhooks target private/loopback
		// addresses. Development only; production must leave it false, or every
		// tenant becomes an SSRF probe against the internal network.
		AllowPrivateWebhooks bool
		// SSEMaxStreams bounds concurrent /events/stream connections per
		// process. Streams share one database LISTEN connection, but each still
		// consumes a response goroutine and fan-out buffer. Streams over the cap
		// get 503 + Retry-After; EventSource reconnects on its own.
		SSEMaxStreams int
	}
	// EmailIn is the inbound e-mail gateway: an IMAP poller that turns
	// messages into incident tickets. Off by default; a deployment that
	// enables it points the worker at one mailbox whose senders become
	// requesters. TLS should stay on anywhere the wire leaves the host.
	EmailIn struct {
		Enabled   bool
		Host      string
		Port      int
		TLS       bool // implicit TLS (imaps)
		StartTLS  bool // plain connect, then STARTTLS before LOGIN
		User      string
		Password  string
		Mailbox   string
		Tenant    string // tenant slug that receives the mail
		PollEvery time.Duration
		// AutoProvision creates password-less requesters for unknown senders.
		// Default false: those messages are quarantined. When true, creations
		// are capped at ProvisionPerHour for the tenant.
		AutoProvision    bool
		ProvisionPerHour int
		// AuthservID, when set, is the Authentication-Results authserv-id
		// that must appear before a dkim=pass or spf=pass result is trusted.
		AuthservID string
	}
	// Auth tunes the session lifecycle.
	Auth struct {
		// MaxSessions is how many concurrent live sessions one user may hold;
		// logging in beyond that revokes the oldest first. 0 = unlimited.
		MaxSessions int
	}
	// Flags gate operator features that need mail, an IdP, or an external
	// channel. Each defaults off so a deployment without that setup still boots.
	Flags struct {
		PasswordReset bool
		OIDC          bool
		MFA           bool
		Avatars       bool
		NotifyPush    bool
		NotifySMS     bool
	}
	// OIDC is read only when Flags.OIDC is on. Empty settings keep the
	// callback refusing even if the flag is flipped without a provider.
	OIDC struct {
		Issuer, ClientID, ClientSecret, RedirectURL string
	}
	// Audit governs retention of the tamper-evident trail.
	Audit struct {
		// RetentionDays is how long audit rows live before the worker purges
		// them (recording a chain anchor as it goes). 0 means keep forever.
		RetentionDays int
	}
	// Retention is the worker sweep for operational tables. A zero duration
	// keeps that table forever. Batch is the per-statement delete size.
	Retention struct {
		Batch                  int
		Outbox                 time.Duration
		Notifications          time.Duration
		NotificationDeliveries time.Duration
		WebhookDeliveries      time.Duration
		Sessions               time.Duration
		MCPToolCalls           time.Duration
		RuleExecutions         time.Duration
		AutomationRuns         time.Duration
		KBViews                time.Duration
		EmailIngestions        time.Duration
		Idempotency            time.Duration
	}
}

// Load reads configuration from the environment and applies sane defaults for local
// development so `docker compose up` needs no .env file at all.
func Load() (*Config, error) {
	c := &Config{
		Env:         strings.ToLower(strOr(os.Getenv("QUIK_ENV"), "dev")),
		LogLevel:    strOr(os.Getenv("QUIK_LOG_LEVEL"), "info"),
		LogFormat:   strOr(os.Getenv("QUIK_LOG_FORMAT"), "json"),
		HTTPAddr:    strOr(os.Getenv("QUIK_HTTP_ADDR"), ":8080"),
		PublicURL:   strOr(os.Getenv("QUIK_PUBLIC_URL"), "http://localhost:8080"),
		MetricsAddr: os.Getenv("QUIK_METRICS_ADDR"),
		DatabaseURL: os.Getenv("QUIK_DATABASE_URL"),
	}
	// dev migrates on boot so `docker compose up` needs no extra step.
	// Everywhere else a deploy hook runs `quikticket migrate` on its own.
	c.AutoMigrate = boolOr(os.Getenv("QUIK_AUTO_MIGRATE"), c.Env == "dev")
	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("QUIK_DATABASE_URL is required")
	}
	if c.SessionSecret == "" {
		c.SessionSecret = strOr(os.Getenv("QUIK_SESSION_SECRET"), devSessionSecret)
	}
	if err := c.validateReleaseTransport(); err != nil {
		return nil, err
	}

	conns, err := intOr(os.Getenv("QUIK_DB_MAX_CONNS"), 20)
	if err != nil {
		return nil, err
	}
	c.DBMaxConns = int32(conns)

	c.Worker.Enabled = boolOr(os.Getenv("QUIK_WORKER_ENABLED"), true)
	if d, err := durOr(os.Getenv("QUIK_WORKER_INTERVAL"), 2*time.Second); err != nil {
		return nil, err
	} else {
		c.Worker.Interval = d
	}
	if n, err := intOr(os.Getenv("QUIK_WORKER_BATCH"), 200); err != nil {
		return nil, err
	} else {
		c.Worker.BatchSize = n
	}
	loadDur := func(key string, def time.Duration) (time.Duration, error) {
		d, err := durOr(os.Getenv(key), def)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", key, err)
		}
		if d < 0 {
			return 0, fmt.Errorf("%s must not be negative", key)
		}
		return d, nil
	}
	if d, err := loadDur("QUIK_DB_STATEMENT_TIMEOUT", 60*time.Second); err != nil {
		return nil, err
	} else {
		c.StatementTimeout = d
	}
	if d, err := loadDur("QUIK_DB_IDLE_IN_TX_TIMEOUT", 60*time.Second); err != nil {
		return nil, err
	} else {
		c.IdleInTxTimeout = d
	}
	if d, err := loadDur("QUIK_WORKER_JOB_TIMEOUT", 30*time.Second); err != nil {
		return nil, err
	} else {
		c.Worker.JobTimeout = d
	}
	if d, err := loadDur("QUIK_WORKER_DRAIN_TIMEOUT", 60*time.Second); err != nil {
		return nil, err
	} else {
		c.Worker.DrainTimeout = d
	}
	day := 24 * time.Hour
	if n, err := intOr(os.Getenv("QUIK_RETENTION_BATCH"), 1000); err != nil {
		return nil, fmt.Errorf("QUIK_RETENTION_BATCH: %w", err)
	} else if n > 0 {
		c.Retention.Batch = n
	} else {
		c.Retention.Batch = 1000
	}
	if d, err := loadDur("QUIK_RETENTION_OUTBOX", 14*day); err != nil {
		return nil, err
	} else {
		c.Retention.Outbox = d
	}
	if d, err := loadDur("QUIK_RETENTION_NOTIFICATIONS", 90*day); err != nil {
		return nil, err
	} else {
		c.Retention.Notifications = d
	}
	if d, err := loadDur("QUIK_RETENTION_NOTIFICATION_DELIVERIES", 30*day); err != nil {
		return nil, err
	} else {
		c.Retention.NotificationDeliveries = d
	}
	if d, err := loadDur("QUIK_RETENTION_WEBHOOK_DELIVERIES", 30*day); err != nil {
		return nil, err
	} else {
		c.Retention.WebhookDeliveries = d
	}
	if d, err := loadDur("QUIK_RETENTION_SESSIONS", 7*day); err != nil {
		return nil, err
	} else {
		c.Retention.Sessions = d
	}
	if d, err := loadDur("QUIK_RETENTION_MCP_TOOL_CALLS", 30*day); err != nil {
		return nil, err
	} else {
		c.Retention.MCPToolCalls = d
	}
	if d, err := loadDur("QUIK_RETENTION_RULE_EXECUTIONS", 30*day); err != nil {
		return nil, err
	} else {
		c.Retention.RuleExecutions = d
	}
	if d, err := loadDur("QUIK_RETENTION_AUTOMATION_RUNS", 90*day); err != nil {
		return nil, err
	} else {
		c.Retention.AutomationRuns = d
	}
	if d, err := loadDur("QUIK_RETENTION_KB_VIEWS", 90*day); err != nil {
		return nil, err
	} else {
		c.Retention.KBViews = d
	}
	if d, err := loadDur("QUIK_RETENTION_EMAIL_INGESTIONS", 90*day); err != nil {
		return nil, err
	} else {
		c.Retention.EmailIngestions = d
	}
	if d, err := loadDur("QUIK_RETENTION_IDEMPOTENCY", 24*time.Hour); err != nil {
		return nil, err
	} else {
		c.Retention.Idempotency = d
	}

	c.SMTP.Host = strings.TrimSpace(os.Getenv("QUIK_SMTP_HOST"))
	c.SMTP.Port = 587
	if n, err := strconv.Atoi(os.Getenv("QUIK_SMTP_PORT")); err == nil && n > 0 {
		c.SMTP.Port = n
	}
	c.SMTP.Username = os.Getenv("QUIK_SMTP_USERNAME")
	c.SMTP.Password = os.Getenv("QUIK_SMTP_PASSWORD")
	c.SMTP.From = strOr(os.Getenv("QUIK_SMTP_FROM"), "quikticket@localhost")
	c.SMTP.EHLOHost = strings.TrimSpace(os.Getenv("QUIK_SMTP_EHLO_HOST"))
	c.SMTP.AllowPlaintext = boolOr(os.Getenv("QUIK_SMTP_ALLOW_PLAINTEXT"), false)
	c.Notify.BaseURL = strings.TrimRight(strOr(os.Getenv("QUIK_NOTIFY_BASE_URL"), c.PublicURL), "/")
	c.Notify.DigestHour = 8
	if n, err := strconv.Atoi(os.Getenv("QUIK_NOTIFY_DIGEST_HOUR")); err == nil && n >= 0 && n < 24 {
		c.Notify.DigestHour = n
	}
	c.Notify.AllowPrivateWebhooks = boolOr(os.Getenv("QUIK_WEBHOOK_ALLOW_PRIVATE"), false)
	n, sseErr := intOr(os.Getenv("QUIK_SSE_MAX_STREAMS"), 10)
	if sseErr != nil || n < 1 {
		n = 10
	}
	c.Notify.SSEMaxStreams = n

	c.EmailIn.Enabled = boolOr(os.Getenv("QUIK_EMAILIN_ENABLED"), false)
	c.EmailIn.Host = os.Getenv("QUIK_EMAILIN_HOST")
	port, err := intOr(os.Getenv("QUIK_EMAILIN_PORT"), 993)
	if err != nil {
		return nil, fmt.Errorf("QUIK_EMAILIN_PORT: %w", err)
	}
	c.EmailIn.Port = port
	c.EmailIn.TLS = boolOr(os.Getenv("QUIK_EMAILIN_TLS"), true)
	c.EmailIn.StartTLS = boolOr(os.Getenv("QUIK_EMAILIN_STARTTLS"), false)
	c.EmailIn.AutoProvision = boolOr(os.Getenv("QUIK_EMAILIN_AUTO_PROVISION"), false)
	provPerHour, err := intOr(os.Getenv("QUIK_EMAILIN_PROVISION_PER_HOUR"), 5)
	if err != nil {
		return nil, fmt.Errorf("QUIK_EMAILIN_PROVISION_PER_HOUR: %w", err)
	}
	if provPerHour < 0 {
		provPerHour = 0
	}
	c.EmailIn.ProvisionPerHour = provPerHour
	c.EmailIn.AuthservID = strings.TrimSpace(os.Getenv("QUIK_EMAILIN_AUTHSERV_ID"))
	c.EmailIn.User = os.Getenv("QUIK_EMAILIN_USER")
	c.EmailIn.Password = os.Getenv("QUIK_EMAILIN_PASSWORD")
	c.EmailIn.Mailbox = strOr(os.Getenv("QUIK_EMAILIN_MAILBOX"), "INBOX")
	c.EmailIn.Tenant = strOr(os.Getenv("QUIK_EMAILIN_TENANT"), "demo")
	every, err := durOr(os.Getenv("QUIK_EMAILIN_POLL_INTERVAL"), 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("QUIK_EMAILIN_POLL_INTERVAL: %w", err)
	}
	c.EmailIn.PollEvery = every
	c.Auth.MaxSessions = 5
	if n, err := strconv.Atoi(strOr(os.Getenv("QUIK_AUTH_MAX_SESSIONS"), "5")); err == nil && n >= 0 {
		c.Auth.MaxSessions = n
	}
	c.Audit.RetentionDays = 365
	if n, err := strconv.Atoi(strOr(os.Getenv("QUIK_AUDIT_RETENTION_DAYS"), "365")); err == nil && n >= 0 {
		c.Audit.RetentionDays = n
	}

	c.Bootstrap.TenantSlug = strOr(os.Getenv("QUIK_BOOTSTRAP_TENANT"), "demo")
	c.Bootstrap.TenantName = strOr(os.Getenv("QUIK_BOOTSTRAP_TENANT_NAME"), "Demo Corp")
	c.Bootstrap.AdminEmail = strings.ToLower(strOr(os.Getenv("QUIK_BOOTSTRAP_ADMIN_EMAIL"), "admin@demo.local"))
	c.Bootstrap.AdminPassword = strOr(os.Getenv("QUIK_BOOTSTRAP_ADMIN_PASSWORD"), "ChangeMe!23")
	c.Bootstrap.AgentEmail = strings.ToLower(strOr(os.Getenv("QUIK_BOOTSTRAP_AGENT_EMAIL"), "agent@demo.local"))
	c.Bootstrap.AgentPassword = strOr(os.Getenv("QUIK_BOOTSTRAP_AGENT_PASSWORD"), "ChangeMe!23")
	c.Bootstrap.RequesterEmail = strings.ToLower(strOr(os.Getenv("QUIK_BOOTSTRAP_REQUESTER_EMAIL"), "requester@demo.local"))
	c.Bootstrap.RequesterPassword = strOr(os.Getenv("QUIK_BOOTSTRAP_REQUESTER_PASSWORD"), "ChangeMe!23")
	c.Bootstrap.BreakGlass = boolOr(os.Getenv("QUIK_SEED_BREAK_GLASS"), false)

	c.MCP.Enabled = boolOr(os.Getenv("QUIK_MCP_ENABLED"), true)
	// Production refuses anonymous MCP. Dev and test stay open unless the
	// operator sets the variable. "production" is accepted alongside "prod".
	c.MCP.RequireToken = boolOr(os.Getenv("QUIK_MCP_REQUIRE_TOKEN"), c.Env == "prod" || c.Env == "production")
	c.MCP.MaxReqSizeBytes = int64Or(os.Getenv("QUIK_MCP_MAX_BYTES"), 4<<20)
	if f, err := floatOr(os.Getenv("QUIK_MCP_CALLS_PER_SEC"), 20); err != nil {
		return nil, fmt.Errorf("QUIK_MCP_CALLS_PER_SEC: %w", err)
	} else {
		c.MCP.CallsPerSecond = f
	}
	if n, err := intOr(os.Getenv("QUIK_MCP_CALL_BURST"), 100); err != nil {
		return nil, fmt.Errorf("QUIK_MCP_CALL_BURST: %w", err)
	} else {
		c.MCP.CallBurst = n
	}
	if f, err := floatOr(os.Getenv("QUIK_RATE_RPS"), 25); err != nil {
		return nil, fmt.Errorf("QUIK_RATE_RPS: %w", err)
	} else {
		c.Rate.RequestsPerSecond = f
	}
	if n, err := intOr(os.Getenv("QUIK_RATE_BURST"), 100); err != nil {
		return nil, fmt.Errorf("QUIK_RATE_BURST: %w", err)
	} else {
		c.Rate.Burst = n
	}
	if f, err := floatOr(os.Getenv("QUIK_RATE_IP_RPS"), 60); err != nil {
		return nil, fmt.Errorf("QUIK_RATE_IP_RPS: %w", err)
	} else {
		c.Rate.IPPerSecond = f
	}
	if n, err := intOr(os.Getenv("QUIK_RATE_IP_BURST"), 250); err != nil {
		return nil, fmt.Errorf("QUIK_RATE_IP_BURST: %w", err)
	} else {
		c.Rate.IPBurst = n
	}
	c.Rate.MaxBodyBytes = int64Or(os.Getenv("QUIK_MAX_BODY_BYTES"), 32<<20)

	// Unset follows the public URL: an https site must not mint a session
	// cookie the browser will also send on cleartext. QUIK_COOKIE_SECURE=false
	// still opts out (local HTTP in front of a TLS URL), except in production.
	cookieSecureRaw := strings.TrimSpace(os.Getenv("QUIK_COOKIE_SECURE"))
	c.Security.CookieSecure = boolOr(cookieSecureRaw, strings.HasPrefix(c.PublicURL, "https://"))
	if err := c.validateProductionCookies(cookieSecureRaw); err != nil {
		return nil, err
	}
	c.Flags.PasswordReset = boolOr(os.Getenv("QUIK_PASSWORD_RESET"), false)
	c.Flags.OIDC = boolOr(os.Getenv("QUIK_OIDC_ENABLED"), false)
	c.Flags.MFA = boolOr(os.Getenv("QUIK_MFA_ENABLED"), false)
	c.Flags.Avatars = boolOr(os.Getenv("QUIK_AVATARS"), false)
	c.Flags.NotifyPush = boolOr(os.Getenv("QUIK_NOTIFY_PUSH"), false)
	c.Flags.NotifySMS = boolOr(os.Getenv("QUIK_NOTIFY_SMS"), false)
	c.OIDC.Issuer = os.Getenv("QUIK_OIDC_ISSUER")
	c.OIDC.ClientID = os.Getenv("QUIK_OIDC_CLIENT_ID")
	c.OIDC.ClientSecret = os.Getenv("QUIK_OIDC_CLIENT_SECRET")
	c.OIDC.RedirectURL = os.Getenv("QUIK_OIDC_REDIRECT_URL")
	c.Security.CookieDomain = os.Getenv("QUIK_COOKIE_DOMAIN")
	c.Security.TrustedProxies = splitOr(os.Getenv("QUIK_TRUSTED_PROXIES"))
	c.Security.AllowedOrigins = strings.Split(strOr(os.Getenv("QUIK_ALLOWED_ORIGINS"), "http://localhost:3000"), ",")
	if n, err := intOr(os.Getenv("QUIK_LOCKOUT_MINUTES"), 15); err != nil {
		return nil, err
	} else {
		c.Security.LockoutMinutes = n
	}
	if n, err := intOr(os.Getenv("QUIK_SESSION_HOURS"), 24*14); err != nil {
		return nil, err
	} else {
		c.Security.SessionHours = n
	}

	c.Storage.Driver = strOr(os.Getenv("QUIK_STORAGE_DRIVER"), "local")
	c.Storage.Dir = strOr(os.Getenv("QUIK_STORAGE_DIR"), "/var/lib/quikticket/attachments")
	c.Storage.S3.Bucket = os.Getenv("QUIK_S3_BUCKET")
	c.Storage.S3.Region = strOr(os.Getenv("QUIK_S3_REGION"), "us-east-1")
	c.Storage.S3.Endpoint = os.Getenv("QUIK_S3_ENDPOINT")
	c.Storage.S3.AccessKey = os.Getenv("QUIK_S3_ACCESS_KEY")
	c.Storage.S3.SecretKey = os.Getenv("QUIK_S3_SECRET_KEY")
	// Path-style is off unless asked: AWS buckets created after 2020 reject
	// path-style URLs. MinIO (compose s3 profile) sets QUIK_S3_PATH_STYLE=true.
	c.Storage.S3.UsePathStyle = boolOr(os.Getenv("QUIK_S3_PATH_STYLE"), false)
	c.Storage.S3.Prefix = strings.Trim(strings.TrimSpace(os.Getenv("QUIK_S3_PREFIX")), "/")

	c.LLM.BaseURL = os.Getenv("QUIK_LLM_BASE_URL")
	c.LLM.APIKey = os.Getenv("QUIK_LLM_API_KEY")
	c.LLM.Model = strOr(os.Getenv("QUIK_LLM_MODEL"), "gpt-5-mini")
	c.LLM.EmbedModel = strOr(os.Getenv("QUIK_LLM_EMBED_MODEL"), "text-embedding-3-small")
	c.LLM.Enabled = c.LLM.BaseURL != "" && c.LLM.APIKey != ""
	embedTick, err := intOr(os.Getenv("QUIK_AI_EMBED_PER_TICK"), 40)
	if err != nil {
		return nil, fmt.Errorf("QUIK_AI_EMBED_PER_TICK: %w", err)
	}
	if embedTick < 1 {
		embedTick = 40
	}
	c.LLM.EmbedPerTick = embedTick
	aiPerHour, err := intOr(os.Getenv("QUIK_AI_REQUESTS_PER_HOUR"), 240)
	if err != nil {
		return nil, fmt.Errorf("QUIK_AI_REQUESTS_PER_HOUR: %w", err)
	}
	if aiPerHour < 1 {
		aiPerHour = 240
	}
	c.LLM.RequestsPerHour = aiPerHour

	return c, nil
}

// devSessionSecret is a fixed development-only key. Production and staging must supply their own.
const devSessionSecret = "dev-only-insecure-session-secret-change-me"

// DevSessionSecret is the documented local default from .env.example.
// Outside production, session verifiers stay unkeyed when this value is in use
// so a stock compose stack does not invalidate its own cookies.
func DevSessionSecret() string { return devSessionSecret }

// IsProduction reports whether QUIK_ENV is the prod alias or the chart value "production".
func (c *Config) IsProduction() bool {
	if c == nil {
		return false
	}
	switch c.Env {
	case "prod", "production":
		return true
	default:
		return false
	}
}

// RequiresReleaseGuards reports whether the HTTPS and session-secret checks apply.
// Staging is included so a pre-production namespace cannot boot with dev defaults.
func (c *Config) RequiresReleaseGuards() bool {
	return c.IsProduction() || (c != nil && c.Env == "staging")
}

func (c *Config) validateReleaseTransport() error {
	if !c.RequiresReleaseGuards() {
		return nil
	}
	if c.SessionSecret == devSessionSecret {
		return fmt.Errorf("QUIK_SESSION_SECRET must be set when QUIK_ENV is %s", c.Env)
	}
	if !strings.HasPrefix(c.PublicURL, "https://") {
		return fmt.Errorf("QUIK_PUBLIC_URL must be an https:// URL when QUIK_ENV is %s", c.Env)
	}
	return nil
}

func (c *Config) validateProductionCookies(cookieSecureRaw string) error {
	if !c.IsProduction() || cookieSecureRaw == "" {
		return nil
	}
	secure, err := strconv.ParseBool(cookieSecureRaw)
	if err != nil || !secure {
		return fmt.Errorf("QUIK_COOKIE_SECURE=false is not allowed when QUIK_ENV is %s", c.Env)
	}
	return nil
}

// LockoutMinutes is how long an identity stays locked after repeated bad passwords.
func (c *Config) LockoutMinutes() int {
	if c.Security.LockoutMinutes <= 0 {
		return 15
	}
	return c.Security.LockoutMinutes
}

// SessionLifetime is how long a browser session stays valid.
func (c *Config) SessionLifetime() time.Duration {
	if c.Security.SessionHours <= 0 {
		return 14 * 24 * time.Hour
	}
	return time.Duration(c.Security.SessionHours) * time.Hour
}

func strOr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func boolOr(v string, def bool) bool {
	if strings.TrimSpace(v) == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

func intOr(v string, def int) (int, error) {
	if strings.TrimSpace(v) == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("bad integer %q: %w", v, err)
	}
	return n, nil
}

func floatOr(v string, def float64) (float64, error) {
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, err
	}
	return f, nil
}

func int64Or(v string, def int64) int64 {
	if strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func durOr(v string, def time.Duration) (time.Duration, error) {
	if strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("bad duration %q: %w", v, err)
	}
	return d, nil
}

func splitOr(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
