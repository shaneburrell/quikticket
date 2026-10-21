package authz

import (
	"context"
	"testing"

	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestRoleDefaults(t *testing.T) {
	cases := []struct {
		role    string
		allowed []string
		denied  []string
	}{
		{tenant.RoleAdmin, []string{TicketsRead, TicketsDelete, TokenManage, AdminAll, SLAConfig}, nil},
		{tenant.RoleManager, []string{TicketsTransition, ChangeApprove, SLAConfig, ReportRead, UserInvite},
			[]string{TokenManage, TicketsDelete}},
		{tenant.RoleAgent, []string{TicketsRead, TicketsCreate, TicketsAssign, CMDBWrite, KBWrite, ReportRead},
			[]string{ChangeApprove, SLAConfig, TokenManage, UserInvite}},
		{tenant.RoleRequester, []string{TicketsRead, TicketsCreate, KBRead},
			[]string{TicketsUpdate, TicketsAssign, CMDBRead, ReportRead, TokenManage}},
		{tenant.RoleReadonly, []string{TicketsRead, CMDBRead, KBRead, ReportRead},
			[]string{TicketsCreate, TicketsUpdate, TicketsTransition, CMDBWrite, KBWrite}},
	}

	for _, tc := range cases {
		g := GrantFor(tenant.Actor{Role: tc.role}, nil)
		for _, perm := range tc.allowed {
			if !g.Allows(perm) {
				t.Errorf("%s should allow %s", tc.role, perm)
			}
		}
		for _, perm := range tc.denied {
			if g.Allows(perm) {
				t.Errorf("%s should NOT allow %s", tc.role, perm)
			}
		}
	}
}

func TestUnknownRoleGrantsNothing(t *testing.T) {
	g := GrantFor(tenant.Actor{Role: "tourist"}, nil)
	if g.Allows(TicketsRead) {
		t.Error("an unknown role must fail closed")
	}
	if len(DefaultPermissions("tourist")) != 0 {
		t.Error("unknown role should have no default permissions")
	}
}

func TestCustomRoleReplacesDefaults(t *testing.T) {
	// A tenant that narrows "agent" to a hand-picked list: the defaults disappear.
	g := GrantFor(tenant.Actor{Role: tenant.RoleAgent}, []string{TicketsRead, KBRead})
	if !g.Allows(TicketsRead) {
		t.Error("custom grant should honour the listed permission")
	}
	if g.Allows(TicketsAssign) {
		t.Error("custom role must not inherit the built-in agent defaults")
	}
}

func TestScopesNarrowButNeverWiden(t *testing.T) {
	agent := GrantFor(tenant.Actor{
		Role:   tenant.RoleAgent,
		Scopes: []string{TicketsRead, TicketsAssign, ChangeApprove},
	}, nil)
	if !agent.Allows(TicketsRead) {
		t.Error("scoped permission should be allowed")
	}
	if agent.Allows(TicketsCreate) {
		t.Error("an unscoped-but-held permission must be denied once scopes are present")
	}
	if agent.Allows(ChangeApprove) {
		t.Error("scope must not exceed what the role holds: agents cannot approve changes")
	}

	// Scopes that name nothing the role holds deny everything (fail closed).
	empty := GrantFor(tenant.Actor{Role: tenant.RoleReadonly, Scopes: []string{TicketsDelete}}, nil)
	if empty.Allows(TicketsRead) {
		t.Error("a scope the role does not hold must grant nothing")
	}
	if len(empty.Effective()) != 0 {
		t.Errorf("Effective() = %v, want empty", empty.Effective())
	}
}

func TestScopesOnAdminCannotEscalateBeyondKnownPermissions(t *testing.T) {
	// Admin holds "*". A scoped admin token keeps only its scopes...
	scoped := GrantFor(tenant.Actor{Role: tenant.RoleAdmin, Scopes: []string{TicketsRead}}, nil)
	if !scoped.Allows(TicketsRead) {
		t.Fatal("scoped admin token lost the permission it asked for")
	}
	if scoped.Allows(TokenManage) {
		t.Error("scoped admin token must not keep the rest of the wildcard")
	}
	// ...but a made-up scope is not a way to invent a permission.
	madeUp := GrantFor(tenant.Actor{Role: tenant.RoleAdmin, Scopes: []string{"everything:please"}}, nil)
	if madeUp.Allows(TicketsDelete) {
		t.Error("an invented scope must not unlock other permissions")
	}
}

func TestWildcardMatchingIsOneDirectional(t *testing.T) {
	if !matches("tickets:*", TicketsRead) {
		t.Error("module wildcard should match a member permission")
	}
	if matches(TicketsRead, "tickets:*") {
		t.Error("a specific grant must never match a wildcard request")
	}
	if !matches(SystemAll, "anything:at_all") {
		t.Error("* should match everything")
	}
}

func TestRequireAndCan(t *testing.T) {
	actor := tenant.Actor{UserID: "u1", Role: tenant.RoleRequester}
	ctx := WithGrant(tenant.WithActor(context.Background(), actor), GrantFor(actor, nil))

	if !Can(ctx, TicketsCreate) {
		t.Error("requester may create tickets")
	}
	if err := Require(ctx, TicketsDelete); err == nil {
		t.Error("Require should deny requester deletes")
	} else if err.Error() == "" {
		t.Error("denial must name the permission")
	}

	// No actor at all: anonymous requests never pass authz.
	if Can(context.Background(), TicketsRead) {
		t.Error("anonymous context must not be authorized")
	}
	if err := Require(context.Background(), TicketsRead); err == nil {
		t.Error("Require must fail for anonymous callers")
	}
}

func TestGrantForDoesNotAliasDefaultSlice(t *testing.T) {
	g := GrantFor(tenant.Actor{Role: tenant.RoleAgent}, nil)
	if len(g.Permissions) > 0 {
		g.Permissions[0] = "mutated"
	}
	fresh := DefaultPermissions(tenant.RoleAgent)
	if len(fresh) > 0 && fresh[0] == "mutated" {
		t.Fatal("GrantFor aliased the shared default slice; callers could corrupt every role")
	}
}

func TestAllCoversDocumentedPermissions(t *testing.T) {
	all := All()
	if len(all) < 20 {
		t.Fatalf("All() returned only %d permissions", len(all))
	}
	seen := map[string]bool{}
	for _, p := range all {
		if seen[p] {
			t.Errorf("duplicate permission in All(): %s", p)
		}
		seen[p] = true
	}
	for _, must := range []string{TicketsRead, CMDBWrite, ChangeApprove, KBPublish, TokenManage, AdminAll} {
		if !seen[must] {
			t.Errorf("All() is missing %s", must)
		}
	}
}
