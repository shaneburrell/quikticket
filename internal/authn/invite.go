package authn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

const inviteTTL = 7 * 24 * time.Hour

// InviteResult is a newly issued invitation. Token is the plaintext link secret
// and is not stored.
type InviteResult struct {
	ID        string
	Email     string
	Role      string
	Token     string
	ExpiresAt time.Time
}

var (
	// ErrBadEmail is a caller-facing rejection of an invite address.
	ErrBadEmail = errors.New("a valid email is required")
	// ErrBadRole is a caller-facing rejection of an unknown role name.
	ErrBadRole = errors.New("unknown role")
	// ErrRoleNotGrantable is returned when the inviter's grant does not cover
	// the target role.
	ErrRoleNotGrantable = errors.New("you cannot invite a role with permissions you do not hold")
)

// CreateInvite issues an invitation for the actor on ctx. Pending invites for
// the same tenant and email are expired in the same transaction, which also
// records the audit row. The caller's tenant id comes from the actor, not from
// an argument.
func (s *Service) CreateInvite(ctx context.Context, email, role string) (InviteResult, error) {
	actor, ok := tenant.FromContext(ctx)
	if !ok || actor.UserID == "" || actor.TenantID == "" {
		return InviteResult{}, authz.ErrNoActor
	}
	if err := authz.Require(ctx, authz.UserInvite); err != nil {
		return InviteResult{}, err
	}
	email = NormalizeEmail(email)
	if !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
		return InviteResult{}, ErrBadEmail
	}
	if role == "" {
		role = tenant.RoleRequester
	}
	if !knownRole(role) {
		return InviteResult{}, fmt.Errorf("%w: %s", ErrBadRole, role)
	}
	grant, ok := authz.GrantFrom(ctx)
	if !ok || !CanGrantRole(grant, role) {
		return InviteResult{}, ErrRoleNotGrantable
	}
	secret, err := NewToken(32)
	if err != nil {
		return InviteResult{}, err
	}
	expires := s.clock.Now().UTC().Add(inviteTTL)
	var id string
	err = db.RunInTenantTx(ctx, s.pool, actor.TenantID, func(ctx context.Context, q db.Querier) error {
		ident := repo.NewIdentity(q)
		if err := ident.SupersedePendingInvites(ctx, actor.TenantID, email); err != nil {
			return err
		}
		created, err := ident.CreateInvite(ctx, actor.TenantID, email, role, HashToken(secret), actor.UserID, expires)
		if err != nil {
			return err
		}
		id = created
		detail, err := json.Marshal(map[string]string{
			"email": email, "role": role, "invite_id": id,
		})
		if err != nil {
			return err
		}
		return ident.RecordAuthAudit(ctx, actor.TenantID, actor.UserID, actor.Email,
			"invite.create", "ok", actor.Via, "", "", detail)
	})
	if err != nil {
		return InviteResult{}, fmt.Errorf("authn: create invite: %w", err)
	}
	return InviteResult{ID: id, Email: email, Role: role, Token: secret, ExpiresAt: expires}, nil
}

func knownRole(role string) bool {
	for _, name := range authz.Roles() {
		if name == role {
			return true
		}
	}
	return false
}
