package config

import (
	"os"
	"strings"
	"testing"
)

// setenv starts from an empty QUIK_* environment: CI and `make test-db` export
// QUIK_ENV/QUIK_SESSION_SECRET for the DB suites, which would otherwise leak in here.
func setenv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, e := range os.Environ() {
		if k, _, ok := strings.Cut(e, "="); ok && strings.HasPrefix(k, "QUIK_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	t.Setenv("QUIK_DATABASE_URL", "postgres://u:p@localhost:5432/qt")
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadDefaults(t *testing.T) {
	setenv(t, nil)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Env != "dev" {
		t.Errorf("Env = %q, want dev", cfg.Env)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.DBMaxConns != 20 {
		t.Errorf("DBMaxConns = %d, want 20", cfg.DBMaxConns)
	}
	if !cfg.Worker.Enabled || cfg.Worker.Interval <= 0 {
		t.Errorf("worker should be enabled with an interval: %+v", cfg.Worker)
	}
	if cfg.Bootstrap.TenantSlug != "demo" {
		t.Errorf("tenant slug = %q, want demo", cfg.Bootstrap.TenantSlug)
	}
	if cfg.MCP.RequireToken {
		t.Error("MCP token requirement should default off for local dev")
	}
	if cfg.Security.CookieSecure {
		t.Error("CookieSecure should stay off for the default http public URL")
	}
	if cfg.Flags.PasswordReset || cfg.Flags.OIDC || cfg.Flags.MFA || cfg.Flags.Avatars || cfg.Flags.NotifyPush || cfg.Flags.NotifySMS {
		t.Errorf("operator flags default off, got %+v", cfg.Flags)
	}
	if cfg.MCP.MaxReqSizeBytes <= 0 {
		t.Error("MCP max request size must be positive")
	}
	if !cfg.AutoMigrate {
		t.Error("AutoMigrate should default on in dev")
	}
	if cfg.StatementTimeout.Seconds() != 60 || cfg.IdleInTxTimeout.Seconds() != 60 {
		t.Errorf("db timeouts = %s / %s, want 60s / 60s", cfg.StatementTimeout, cfg.IdleInTxTimeout)
	}
}

func TestLoadRequiresDatabase(t *testing.T) {
	t.Setenv("QUIK_DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected an error when QUIK_DATABASE_URL is unset")
	}
}

func TestLoadProductionGuards(t *testing.T) {
	t.Run("rejects dev session secret", func(t *testing.T) {
		setenv(t, map[string]string{"QUIK_ENV": "prod", "QUIK_PUBLIC_URL": "https://qt.example.com"})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: prod must set QUIK_SESSION_SECRET")
		}
	})

	t.Run("rejects http public url", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "prod",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "http://qt.example.com",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: prod must use https")
		}
	})

	t.Run("accepts a hardened prod config", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "prod",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://qt.example.com",
			"QUIK_COOKIE_SECURE":  "true",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.Security.CookieSecure {
			t.Error("CookieSecure should be true")
		}
		if !cfg.MCP.RequireToken {
			t.Error("QUIK_MCP_REQUIRE_TOKEN should default on in prod")
		}
		if cfg.AutoMigrate {
			t.Error("AutoMigrate should default off outside dev")
		}
	})

	t.Run("production alias requires an MCP token", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "production",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://qt.example.com",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.MCP.RequireToken {
			t.Error("env=production should default QUIK_MCP_REQUIRE_TOKEN on")
		}
		if cfg.AutoMigrate {
			t.Error("AutoMigrate should default off for the production alias")
		}
	})

	t.Run("explicit false still disables the MCP token requirement", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":               "prod",
			"QUIK_SESSION_SECRET":    "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":        "https://qt.example.com",
			"QUIK_MCP_REQUIRE_TOKEN": "false",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.MCP.RequireToken {
			t.Error("explicit QUIK_MCP_REQUIRE_TOKEN=false must win")
		}
	})

	t.Run("https public url secures cookies when the flag is unset", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_PUBLIC_URL": "https://qt.example.com",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.Security.CookieSecure {
			t.Error("CookieSecure should follow an https public URL")
		}
	})

	t.Run("explicit false stays insecure on https", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_PUBLIC_URL":    "https://qt.example.com",
			"QUIK_COOKIE_SECURE": "false",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Security.CookieSecure {
			t.Error("QUIK_COOKIE_SECURE=false should opt out")
		}
	})

	t.Run("chart value production", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "production",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://qt.example.com",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Env != "production" {
			t.Errorf("Env = %q, want production", cfg.Env)
		}
		if !cfg.IsProduction() {
			t.Error("IsProduction() should treat the chart value production as production")
		}
		if !cfg.Security.CookieSecure {
			t.Error("CookieSecure should follow the https public URL")
		}
	})

	t.Run("production rejects cookie secure false", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "production",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://qt.example.com",
			"QUIK_COOKIE_SECURE":  "false",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: production must not set QUIK_COOKIE_SECURE=false")
		}
	})

	t.Run("production alias prod still guarded", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":            "prod",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://qt.example.com",
			"QUIK_COOKIE_SECURE":  "false",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: prod must not set QUIK_COOKIE_SECURE=false")
		}
	})

	t.Run("staging requires https and a real session secret", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUIK_ENV":        "staging",
			"QUIK_PUBLIC_URL": "https://staging.example.com",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: staging must set QUIK_SESSION_SECRET")
		}
		setenv(t, map[string]string{
			"QUIK_ENV":            "staging",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "http://staging.example.com",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error: staging must use https")
		}
		setenv(t, map[string]string{
			"QUIK_ENV":            "staging",
			"QUIK_SESSION_SECRET": "a-real-secret-value-here",
			"QUIK_PUBLIC_URL":     "https://staging.example.com",
			"QUIK_COOKIE_SECURE":  "false",
		})
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.IsProduction() {
			t.Error("staging is not production")
		}
		if cfg.Security.CookieSecure {
			t.Error("staging may still opt out of the secure cookie flag")
		}
	})
}

func TestLoadParsesListsAndDurations(t *testing.T) {
	setenv(t, map[string]string{
		"QUIK_TRUSTED_PROXIES": "10.0.0.0/8, 172.16.0.0/12",
		"QUIK_ALLOWED_ORIGINS": "https://app.example.com,https://admin.example.com",
		"QUIK_WORKER_INTERVAL": "5s",
		"QUIK_WORKER_ENABLED":  "false",
		"QUIK_DB_MAX_CONNS":    "7",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Security.TrustedProxies) != 2 {
		t.Errorf("TrustedProxies = %v, want 2 entries", cfg.Security.TrustedProxies)
	}
	if len(cfg.Security.AllowedOrigins) != 2 {
		t.Errorf("AllowedOrigins = %v, want 2 entries", cfg.Security.AllowedOrigins)
	}
	if cfg.Worker.Enabled {
		t.Error("worker should be disabled")
	}
	if cfg.Worker.Interval.Seconds() != 5 {
		t.Errorf("worker interval = %s, want 5s", cfg.Worker.Interval)
	}
	if cfg.DBMaxConns != 7 {
		t.Errorf("DBMaxConns = %d, want 7", cfg.DBMaxConns)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	setenv(t, map[string]string{"QUIK_DB_MAX_CONNS": "many"})
	if _, err := Load(); err == nil {
		t.Fatal("expected error for non-integer QUIK_DB_MAX_CONNS")
	}

	setenv(t, map[string]string{"QUIK_WORKER_INTERVAL": "soon"})
	if _, err := Load(); err == nil {
		t.Fatal("expected error for unparseable QUIK_WORKER_INTERVAL")
	}
}

func TestLLMEnabledOnlyWhenConfigured(t *testing.T) {
	setenv(t, nil)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Enabled {
		t.Fatal("LLM must be disabled without base url + key")
	}

	setenv(t, map[string]string{"QUIK_LLM_BASE_URL": "https://llm.internal/v1", "QUIK_LLM_API_KEY": "k"})
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.LLM.Enabled {
		t.Fatal("LLM should be enabled when base url and key are set")
	}
}

func TestLoadStorageS3(t *testing.T) {
	setenv(t, nil)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Driver != "local" {
		t.Fatalf("driver = %q, want local", cfg.Storage.Driver)
	}
	if cfg.Storage.S3.UsePathStyle {
		t.Fatal("path-style should default off so AWS virtual-hosted buckets work")
	}
	if cfg.Storage.S3.Prefix != "" {
		t.Fatalf("prefix = %q, want empty", cfg.Storage.S3.Prefix)
	}

	setenv(t, map[string]string{
		"QUIK_STORAGE_DRIVER": "s3",
		"QUIK_S3_BUCKET":      "attachments",
		"QUIK_S3_REGION":      "eu-central-1",
		"QUIK_S3_ENDPOINT":    "http://minio:9000",
		"QUIK_S3_PATH_STYLE":  "true",
		"QUIK_S3_PREFIX":      "/pool/",
		"QUIK_S3_ACCESS_KEY":  "quikticket",
		"QUIK_S3_SECRET_KEY":  "quikticketsecret",
	})
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Driver != "s3" || cfg.Storage.S3.Bucket != "attachments" {
		t.Fatalf("driver=%s bucket=%s", cfg.Storage.Driver, cfg.Storage.S3.Bucket)
	}
	if cfg.Storage.S3.Region != "eu-central-1" || cfg.Storage.S3.Endpoint != "http://minio:9000" {
		t.Fatalf("endpoint = %s %s", cfg.Storage.S3.Region, cfg.Storage.S3.Endpoint)
	}
	if !cfg.Storage.S3.UsePathStyle || cfg.Storage.S3.Prefix != "pool" {
		t.Fatalf("path-style=%v prefix=%q", cfg.Storage.S3.UsePathStyle, cfg.Storage.S3.Prefix)
	}
	if cfg.Storage.S3.AccessKey != "quikticket" || cfg.Storage.S3.SecretKey != "quikticketsecret" {
		t.Fatal("access key and secret were not loaded")
	}
}
