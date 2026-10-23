package change

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// A token whose scopes omit change:read must not decide, even when the role
// would otherwise be allowed to. MCP calls Decide directly, so the check
// lives in the service.
func TestDecideRequiresChangeRead(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(&config.Config{}, nil, logger)
	actor := tenant.Actor{
		UserID:   "00000000-0000-0000-0000-000000000001",
		TenantID: "00000000-0000-0000-0000-000000000002",
		Role:     tenant.RoleAgent,
		Scopes:   []string{authz.ChangeCreate},
	}
	ctx := authz.WithGrant(tenant.WithActor(context.Background(), actor), authz.GrantFor(actor, nil))
	_, _, err := svc.Decide(ctx, "CHG-1", true, "ok")
	var denied authz.ErrDenied
	if !errors.As(err, &denied) {
		t.Fatalf("Decide without change:read: %v, want permission denied", err)
	}
}
