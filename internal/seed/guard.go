package seed

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shaneburrell/quikticket/internal/config"
)

// defaultBootstrapPassword is the value config.Load substitutes for an empty
// QUIK_BOOTSTRAP_*_PASSWORD. It must stay in lockstep with that default.
const defaultBootstrapPassword = "ChangeMe!23"

// ErrRefused is returned when seed.Run is invoked in production or staging
// without an explicit break-glass flag and non-default bootstrap passwords.
var ErrRefused = errors.New("seed: refused")

func guard(cfg *config.Config) error {
	if cfg == nil || !cfg.RequiresReleaseGuards() {
		return nil
	}
	if !cfg.Bootstrap.BreakGlass {
		return fmt.Errorf("%w: QUIK_ENV=%s requires QUIK_SEED_BREAK_GLASS=true and non-default bootstrap passwords", ErrRefused, cfg.Env)
	}
	passwords := []string{
		cfg.Bootstrap.AdminPassword,
		cfg.Bootstrap.AgentPassword,
		cfg.Bootstrap.RequesterPassword,
	}
	for _, password := range passwords {
		if defaultPassword(password) {
			return fmt.Errorf("%w: bootstrap passwords must not be empty or %q when QUIK_ENV=%s", ErrRefused, defaultBootstrapPassword, cfg.Env)
		}
	}
	return nil
}

func defaultPassword(password string) bool {
	password = strings.TrimSpace(password)
	return password == "" || password == defaultBootstrapPassword
}
