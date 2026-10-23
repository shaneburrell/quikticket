package authn

import (
	"crypto/sha256"
	"encoding/base64"
)

// NewPKCE returns an S256 PKCE verifier and its challenge (RFC 7636).
// The verifier is 32 bytes of entropy, which encodes to 43 URL-safe characters.
func NewPKCE() (verifier, challenge string, err error) {
	verifier, err = NewToken(32)
	if err != nil {
		return "", "", err
	}
	return verifier, PKCES256(verifier), nil
}

// PKCES256 is the BASE64URL-encoded SHA-256 of verifier, without padding.
func PKCES256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
