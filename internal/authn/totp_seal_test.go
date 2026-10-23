package authn

import (
	"strings"
	"testing"
)

func TestTOTPEnvelopeRoundTrip(t *testing.T) {
	const secret = "dev-session-secret"
	plain := "JBSWY3DPEHPK3PXP"
	sealed, err := sealTOTPSecret(secret, plain)
	if err != nil {
		t.Fatal(err)
	}
	if sealed == plain || strings.Contains(sealed, plain) {
		t.Fatalf("seed stored in a recoverable form: %s", sealed)
	}
	if !strings.HasPrefix(sealed, totpSealPrefix) || strings.Contains(sealed, ":") {
		t.Fatalf("envelope %q is not a single colon-free token", sealed)
	}
	got, err := openTOTPSecret(secret, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if got != plain {
		t.Fatalf("opened %q", got)
	}
	if _, err := openTOTPSecret("other-secret", sealed); err == nil {
		t.Fatal("a different session secret unwrapped the seed")
	}
	legacy, err := openTOTPSecret(secret, plain)
	if err != nil || legacy != plain {
		t.Fatalf("legacy plaintext: %q %v", legacy, err)
	}
}
