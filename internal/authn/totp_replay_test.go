package authn

import "testing"

func TestTOTPReplayGuardRejectsSameOrOlderStep(t *testing.T) {
	var g totpReplayGuard
	if !g.claim("u1", 100) {
		t.Fatal("first use of a step must be accepted")
	}
	if g.claim("u1", 100) {
		t.Fatal("same step replayed")
	}
	if g.claim("u1", 99) {
		t.Fatal("older step accepted after a newer one")
	}
	if !g.claim("u1", 101) {
		t.Fatal("newer step must be accepted")
	}
	if !g.claim("u2", 100) {
		t.Fatal("steps are tracked per user")
	}
}
