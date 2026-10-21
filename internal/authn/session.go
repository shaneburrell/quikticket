package authn

import (
	"errors"
	"strings"
	"time"
)

// Cookie and header names. The CSRF cookie must stay readable by JavaScript (it is
// compared against a header), while the session cookie is HttpOnly.
const (
	SessionCookieName = "qt_session"
	CSRFCookieName    = "qt_csrf"
	CSRFHeaderName    = "X-CSRF-Token"

	// TokenPrefix marks quikticket API tokens so scanners can identify them.
	TokenPrefix = "qt_"
)

// CSRFLifetime is slightly shorter than the session so a stolen page cannot hold a
// usable CSRF token forever.
const CSRFLifetime = 12 * time.Hour

// ErrInvalidCredentials is returned for any bad login. The message is intentionally
// vague so it cannot be used to enumerate accounts.
var ErrInvalidCredentials = errors.New("invalid email or password")

// NewCSRFToken returns a CSRF token for the double-submit cookie.
func NewCSRFToken() (string, error) { return NewToken(24) }

// SplitScopes parses a comma or space separated scope list.
func SplitScopes(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
