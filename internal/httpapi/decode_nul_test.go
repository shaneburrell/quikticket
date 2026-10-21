package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// NUL bytes detonate Postgres (22021 → 500 before the guard existed). REST
// must answer 400 at the decode boundary, for raw and escaped forms alike,
// while a legit escaped backslash ("\u0000" as literal text) stays valid.
func TestDecodeJSONRejectsNUL(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"clean", `{"title":"fine"}`, http.StatusOK},
		{"escaped nul", `{"title":"a\u0000b"}`, http.StatusBadRequest},
		{"escaped nul uppercase", `{"title":"a\U0000b"}`, http.StatusBadRequest},
		{"literal backslash-u text", `{"title":"path C:\\u0000dir"}`, http.StatusOK},
		{"raw nul", "{\"title\":\"raw" + "\x00" + "\"}", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			var out struct{ Title string }
			ok := decodeJSON(w, r, &out)
			if tc.want == http.StatusOK {
				if !ok {
					t.Fatalf("valid body rejected: %s", w.Body.String())
				}
				return
			}
			if ok {
				t.Fatalf("NUL body accepted, want 400")
			}
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", w.Code)
			}
		})
	}
}
