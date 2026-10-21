package authn

import (
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestCanGrantRole(t *testing.T) {
	manager := authz.GrantFor(tenant.Actor{Role: tenant.RoleManager}, nil)
	admin := authz.GrantFor(tenant.Actor{Role: tenant.RoleAdmin}, nil)

	if CanGrantRole(manager, tenant.RoleAdmin) {
		t.Fatal("manager must not grant admin")
	}
	if !CanGrantRole(admin, tenant.RoleAdmin) {
		t.Fatal("admin must be able to grant admin")
	}
	if !CanGrantRole(manager, tenant.RoleManager) {
		t.Fatal("manager must be able to grant manager")
	}
	if !CanGrantRole(manager, tenant.RoleAgent) {
		t.Fatal("manager must be able to grant agent")
	}
	if !CanGrantRole(manager, tenant.RoleRequester) {
		t.Fatal("manager must be able to grant requester")
	}
	if CanGrantRole(manager, "ceo") {
		t.Fatal("unknown role must be refused")
	}

	// A scoped admin token no longer holds "*", so it cannot grant admin.
	scoped := authz.GrantFor(tenant.Actor{Role: tenant.RoleAdmin, Scopes: []string{authz.UserInvite}}, nil)
	if CanGrantRole(scoped, tenant.RoleAdmin) {
		t.Fatal("scoped token must not grant admin")
	}
}

func TestPasswordUnset(t *testing.T) {
	if !passwordUnset("!") {
		t.Fatal("mail sentinel must count as no password")
	}
	if !passwordUnset("") {
		t.Fatal("empty hash must count as no password")
	}
	if passwordUnset("$argon2id$v=19$m=1") {
		t.Fatal("PHC hash must count as a real password")
	}
}
