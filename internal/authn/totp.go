package authn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP default; authenticators still verify SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"strings"
	"sync"
	"time"
)

// SHA1 is the RFC 6238 / authenticator-app default. It is not used for passwords.

func newTOTPSecret() (string, error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw), nil
}

func totpCode(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	n := bin % 1000000
	out := make([]byte, 6)
	for i := 5; i >= 0; i-- {
		out[i] = byte('0' + n%10)
		n /= 10
	}
	return string(out)
}

// totpMatch accepts the current 30-second step and one step either side.
func totpMatch(secret, code string, now time.Time) bool {
	_, ok := totpMatchStep(secret, code, now)
	return ok
}

// totpMatchStep is totpMatch that also reports which 30-second step matched, so
// callers can refuse to accept the same step twice (RFC 6238 section 5.2).
func totpMatchStep(secret, code string, now time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return 0, false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 {
		return 0, false
	}
	counter := now.Unix() / 30
	var (
		matched int64
		found   bool
	)
	// Check every step (no early return) so timing does not reveal which one hit.
	for _, delta := range []int64{-1, 0, 1} {
		c := counter + delta
		if c < 0 {
			continue
		}
		got := totpCode(key, uint64(c))
		if subtle.ConstantTimeCompare([]byte(got), []byte(code)) == 1 && !found {
			matched, found = c, true
		}
	}
	return matched, found
}

// totpReplayGuard remembers the newest TOTP step accepted per user so a code that
// was already used (or observed) cannot be replayed inside its validity window.
// It is process-local: with several API replicas an attacker's replay is only
// blocked on the replica that saw the first use, which still closes the common
// shoulder-surf / log-capture case; lockout counters cover brute force.
type totpReplayGuard struct {
	mu   sync.Mutex
	last map[string]int64
}

// claim records step for userID and reports false when that step (or an older one)
// was already accepted.
func (g *totpReplayGuard) claim(userID string, step int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last = make(map[string]int64)
	}
	if prev, ok := g.last[userID]; ok && step <= prev {
		return false
	}
	g.last[userID] = step
	// Entries older than the validity window are useless; keep the map bounded.
	if len(g.last) > 4096 {
		for id, s := range g.last {
			if s < step-3 {
				delete(g.last, id)
			}
		}
	}
	return true
}

func (g *totpReplayGuard) reset(userID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.last, userID)
}
