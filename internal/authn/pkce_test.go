package authn

import "testing"

func TestPKCES256Vector(t *testing.T) {
	// RFC 7636 appendix B.
	const (
		verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
		challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	)
	if got := PKCES256(verifier); got != challenge {
		t.Fatalf("S256 = %s, want %s", got, challenge)
	}
}

func TestNewPKCE(t *testing.T) {
	verifier, challenge, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(verifier) < 43 || len(verifier) > 128 {
		t.Fatalf("verifier length %d", len(verifier))
	}
	if challenge != PKCES256(verifier) {
		t.Fatal("challenge does not match the verifier")
	}
	if challenge == verifier {
		t.Fatal("challenge must not be the verifier")
	}
}
