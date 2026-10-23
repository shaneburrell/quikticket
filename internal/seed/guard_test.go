package seed

import (
	"errors"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
)

func TestGuardRefusesReleaseEnvironments(t *testing.T) {
	real := &config.Config{Env: "production"}
	real.Bootstrap.BreakGlass = true
	real.Bootstrap.AdminPassword = "admin-not-default"
	real.Bootstrap.AgentPassword = "agent-not-default"
	real.Bootstrap.RequesterPassword = "requester-not-default"
	if err := guard(real); err != nil {
		t.Fatalf("break-glass with real passwords: %v", err)
	}

	for _, env := range []string{"prod", "production", "staging"} {
		cfg := &config.Config{Env: env}
		cfg.Bootstrap.AdminPassword = defaultBootstrapPassword
		cfg.Bootstrap.AgentPassword = defaultBootstrapPassword
		cfg.Bootstrap.RequesterPassword = defaultBootstrapPassword
		if err := guard(cfg); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s without break-glass: %v", env, err)
		}
		cfg.Bootstrap.BreakGlass = true
		if err := guard(cfg); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s with default passwords: %v", env, err)
		}
		cfg.Bootstrap.AdminPassword = "admin-not-default"
		cfg.Bootstrap.AgentPassword = "agent-not-default"
		cfg.Bootstrap.RequesterPassword = ""
		if err := guard(cfg); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s with an empty password: %v", env, err)
		}
	}

	dev := &config.Config{Env: "dev"}
	dev.Bootstrap.AdminPassword = defaultBootstrapPassword
	dev.Bootstrap.AgentPassword = defaultBootstrapPassword
	dev.Bootstrap.RequesterPassword = defaultBootstrapPassword
	if err := guard(dev); err != nil {
		t.Fatalf("dev may seed the defaults: %v", err)
	}
	if err := guard(nil); err != nil {
		t.Fatalf("nil config is not a release environment: %v", err)
	}
}
