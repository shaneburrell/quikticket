// Package authn implements authentication primitives: password hashing, tokens and
// (from Day 2) sessions and API tokens.
package authn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/alexedwards/argon2id"

	"github.com/shaneburrell/quikticket/internal/config"
)

// Password hashing parameters. Argon2id per OWASP guidance; the cost factors are
// deliberately modest so a 1 vCPU container still logs in quickly — tune upward in
// production via a migration if hardware allows.
const (
	argonMemory      = 64 * 1024 // KiB
	argonIterations  = 3
	argonParallelism = 2
	argonKeyLen      = 32
	argonSaltLen     = 16
)

// HashPassword returns an argon2id PHC string for plaintext.
func HashPassword(plaintext string) (string, error) {
	return argon2id.CreateHash(plaintext, &argon2id.Params{
		Memory:      argonMemory,
		Iterations:  argonIterations,
		Parallelism: argonParallelism,
		KeyLength:   argonKeyLen,
		SaltLength:  argonSaltLen,
	})
}

// VerifyPassword compares plaintext against a stored argon2id hash. A stored hash that
// used weaker parameters still verifies; callers should rehash on success.
func VerifyPassword(plaintext, stored string) bool {
	if plaintext == "" || stored == "" {
		return false
	}
	ok, err := argon2id.ComparePasswordAndHash(plaintext, stored)
	return err == nil && ok
}

// NeedsRehash reports whether stored was produced with weaker parameters than we now
// require, so a successful login can transparently upgrade it.
func NeedsRehash(stored string) bool {
	p, _, _, err := argon2id.DecodeHash(stored)
	if err != nil || p == nil {
		return true
	}
	return p.Memory < argonMemory || p.Iterations < argonIterations
}

// NewToken returns a URL-safe random token of n bytes of entropy, used for API tokens,
// invites and password resets.
func NewToken(n int) (string, error) {
	if n <= 0 {
		n = 32
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("authn: random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the hex sha256 of a token. Only the hash is stored, so a database
// leak cannot be replayed.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum)
}

// HashSessionToken is the stored verifier for a browser session cookie.
// A non-default secret is HMAC-SHA256 keyed material, so rotating
// QUIK_SESSION_SECRET invalidates outstanding cookies. Outside production the
// documented dev default stays on the unkeyed hash so local cookies keep working.
func HashSessionToken(production bool, secret, token string) string {
	if !production && (secret == "" || secret == config.DevSessionSecret()) {
		return HashToken(token)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// ConstantTimeEqual compares two strings without leaking length-independent timing.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// NormalizeEmail lowercases and trims an address for lookup, matching the citext
// column's behaviour.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
