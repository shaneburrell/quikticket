package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The database rejects NUL bytes and invalid UTF-8 in any text it sees, so
// URL-supplied text that carries them could never match anything — measured
// as 500s on q=%00 (four search surfaces) and /tickets/%00. The router now
// refuses them at the edge, the way the JSON body already does. The second
// half of this test is the regression gate: legitimate percent-encoding
// (spaces, plus signs in cursors) must keep passing.
func TestURLTextGuards(t *testing.T) {
	h := newTestServer(t)

	junk := []string{
		"/api/v1/tickets?q=%00",
		"/api/v1/kb/articles?q=%00",
		"/api/v1/cmdb/cis?q=%00",
		"/api/v1/changes?q=%00",
		"/api/v1/tickets/%00",
		"/api/v1/tickets?q=%c0%80",    // overlong-encoded NUL: invalid UTF-8
		"/api/v1/tickets?q=%f0%9f%80", // truncated emoji: invalid UTF-8
	}
	for _, path := range junk {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		// Exactly 400 invalid_text: the guard runs inside the /api/v1 group,
		// ahead of every route's own auth check — a 401/404 here means the
		// junk got through to a handler (which is where it became a 500).
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 from the URL text guard", path, rec.Code)
			continue
		}
		if body := rec.Body.String(); !strings.Contains(body, "invalid_text") {
			t.Errorf("%s: problem code is not invalid_text: %s", path, body)
		}
	}

	fine := []string{
		"/api/v1/tickets?q=vpn%20login",
		"/api/v1/tickets?q=a%2Bb",
		"/api/v1/ping",
	}
	for _, path := range fine {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code >= 500 {
			t.Errorf("legit url %s broken by the guard: %d", path, rec.Code)
		}
	}
}
