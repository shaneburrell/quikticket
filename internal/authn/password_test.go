package authn

import (
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
)

func TestHashAndVerifyPassword(t *testing.T) {
	hash, err := HashPassword("S3cure-Passw0rd!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("hash is not argon2id: %s", hash)
	}
	if hash == "S3cure-Passw0rd!" {
		t.Fatal("hash must not equal plaintext")
	}
	if !VerifyPassword("S3cure-Passw0rd!", hash) {
		t.Error("correct password failed to verify")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Error("wrong password verified")
	}
	if VerifyPassword("", hash) {
		t.Error("empty password verified")
	}
	if VerifyPassword("x", "") {
		t.Error("empty stored hash verified")
	}
}

func TestHashIsSalted(t *testing.T) {
	a, err := HashPassword("same-input")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := HashPassword("same-input")
	if a == b {
		t.Error("two hashes of the same password are identical; salt missing")
	}
}

func TestNeedsRehashDetectsWeakParams(t *testing.T) {
	strong, err := HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	if NeedsRehash(strong) {
		t.Error("fresh hash should not need rehash")
	}
	if !NeedsRehash("not-a-hash") {
		t.Error("undecodable hash should need rehash")
	}
}

func TestTokensAreUniqueAndHashed(t *testing.T) {
	t1, err := NewToken(32)
	if err != nil {
		t.Fatal(err)
	}
	t2, _ := NewToken(32)
	if t1 == t2 {
		t.Error("tokens must be unique")
	}
	if strings.Contains(t1, "+") || strings.Contains(t1, "/") || strings.Contains(t1, "=") {
		t.Errorf("token %q is not URL-safe", t1)
	}
	h1 := HashToken(t1)
	if h1 == t1 {
		t.Error("token hash must not be the token")
	}
	if len(h1) != 64 {
		t.Errorf("sha256 hex should be 64 chars, got %d", len(h1))
	}
	if HashToken(t1) != h1 {
		t.Error("HashToken must be deterministic")
	}
}

func TestHashSessionTokenFollowsSecret(t *testing.T) {
	const token = "session-cookie-value"
	keyed := HashSessionToken(true, "secret-a", token)
	rotated := HashSessionToken(true, "secret-b", token)
	if keyed == rotated {
		t.Fatal("rotating the session secret did not change the verifier")
	}
	if keyed == HashToken(token) {
		t.Fatal("production verifier must be keyed")
	}
	dev := HashSessionToken(false, config.DevSessionSecret(), token)
	if dev != HashToken(token) {
		t.Fatal("the documented dev default must stay unkeyed outside production")
	}
	custom := HashSessionToken(false, "custom-local-secret", token)
	if custom == HashToken(token) || custom == keyed {
		t.Fatal("a non-default secret outside production must be keyed")
	}
}

func TestNormalizeEmail(t *testing.T) {
	got := NormalizeEmail("  MixeD.Case@Example.COM ")
	if got != "mixed.case@example.com" {
		t.Errorf("NormalizeEmail = %q", got)
	}
}
