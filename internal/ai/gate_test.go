package ai_test

// The gate seam proven without a database: with the feature off, every AI
// entry point must refuse with the same sentinel — before the keyword engine,
// before the pool, before any prompt is ever considered. One refusal, four
// doors, zero leaks.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	aisvc "github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type offGate struct{}

func (offGate) Enabled(context.Context, string) bool { return false }

func TestFeatureGateRefusesEveryAIEntry(t *testing.T) {
	cfg := &config.Config{LogLevel: "error"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := aisvc.New(cfg, nil, logger) // nil pool: any DB touch would panic
	svc.SetGate(offGate{})

	actor := tenant.Actor{UserID: "gate-admin", TenantID: "00000000-0000-0000-0000-0000000000aa", Role: "admin"}
	ctx := authz.WithGrant(tenant.WithActor(context.Background(), actor), authz.GrantFor(actor, nil))

	checks := map[string]func() error{
		"triage":            func() error { _, err := svc.Triage(ctx, "INC-1"); return err },
		"similar":           func() error { _, err := svc.SimilarTickets(ctx, "INC-1", 3); return err },
		"summary":           func() error { _, err := svc.Summarize(ctx, "INC-1"); return err },
		"semantic_articles": func() error { _, err := svc.SemanticArticles(ctx, "x", 3); return err },
	}
	for name, call := range checks {
		if err := call(); !errors.Is(err, features.ErrFeatureDisabled) {
			t.Errorf("%s with feature off: %v, want ErrFeatureDisabled", name, err)
		}
	}
}
