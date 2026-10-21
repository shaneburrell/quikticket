package cli

import "testing"

func TestPasswordHashCanVerify(t *testing.T) {
	if !passwordHashCanVerify("$argon2id$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA") {
		t.Error("PHC hash must count as a real password")
	}
	if !passwordHashCanVerify("$") {
		t.Error("a hash that starts with $ is treated as verifiable")
	}
	for _, stored := range []string{"!", "", "x", "argon2id"} {
		if passwordHashCanVerify(stored) {
			t.Errorf("hash %q must not count as a login", stored)
		}
	}
}
