package kb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// SuggestForText and semantic Search must surface a disabled ai_suggestions
// flag instead of degrading to keyword. No database: the sentinel returns
// before any query. Fall-through on other errors is covered with Postgres.
func TestSuggestForTextFeatureDisabled(t *testing.T) {
	svc := New(&config.Config{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetAI(stubSemantic{err: features.ErrFeatureDisabled})

	actor := tenant.Actor{UserID: "u-req", TenantID: "00000000-0000-0000-0000-0000000000aa", Role: tenant.RoleRequester}
	ctx := authz.WithGrant(tenant.WithActor(context.Background(), actor), authz.GrantFor(actor, nil))

	if _, err := svc.SuggestForText(ctx, "password reset", 3); !errors.Is(err, features.ErrFeatureDisabled) {
		t.Fatalf("suggest: got %v", err)
	}
	if _, _, err := svc.Search(ctx, SearchFilter{Q: "password", Semantic: true}); !errors.Is(err, features.ErrFeatureDisabled) {
		t.Fatalf("search: got %v", err)
	}

	// A wrapped sentinel is still the feature gate, not a model outage.
	svc.SetAI(stubSemantic{err: errors.Join(errors.New("ai"), features.ErrFeatureDisabled)})
	if _, err := svc.SuggestForText(ctx, "password reset", 3); !errors.Is(err, features.ErrFeatureDisabled) {
		t.Fatalf("wrapped suggest: got %v", err)
	}
}
