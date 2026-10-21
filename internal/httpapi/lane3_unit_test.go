package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestRequestFingerprintCoversQueryAndBody(t *testing.T) {
	fp := func(url, body string) string {
		r := httptest.NewRequest("POST", url, strings.NewReader(body))
		got, err := requestFingerprint(r)
		if err != nil {
			t.Fatal(err)
		}
		// the downstream handler must still be able to read the body
		rest := new(strings.Builder)
		buf := make([]byte, 64)
		for {
			n, err := r.Body.Read(buf)
			rest.Write(buf[:n])
			if err != nil {
				break
			}
		}
		if rest.String() != body {
			t.Fatalf("body not restored: %q", rest.String())
		}
		return got
	}
	base := fp("/p?a=1", `{"x":1}`)
	if base != fp("/p?a=1", `{"x":1}`) {
		t.Error("same request must fingerprint the same")
	}
	if base == fp("/p?a=2", `{"x":1}`) {
		t.Error("query change must change the fingerprint")
	}
	if base == fp("/p?a=1", `{"x":2}`) {
		t.Error("body change must change the fingerprint")
	}
}

func TestWriteCommonError(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{authz.ErrNoActor, 401, "unauthenticated"},
		{authz.ErrDenied{Permission: "kb:write"}, 403, "permission_denied"},
		{fmt.Errorf("wrap: %w", features.ErrFeatureDisabled), 403, "feature_disabled"},
		{repo.ErrTicketRef, 404, "not_found"},
		{repo.ErrKBRef, 404, "not_found"},
		{fmt.Errorf("wrap: %w", pgx.ErrNoRows), 404, "not_found"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		if !writeCommonError(rec, httptest.NewRequest("GET", "/x", nil), c.err) {
			t.Errorf("%v: not handled", c.err)
			continue
		}
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%v: got %d %s", c.err, rec.Code, rec.Body)
		}
	}
	if writeCommonError(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil), errors.New("boom")) {
		t.Error("unknown errors must fall through to the 500 path")
	}
}

func TestDomainMappersShareCommonErrors(t *testing.T) {
	for name, fn := range map[string]func(http.ResponseWriter, *http.Request, error) bool{
		"kb": writeKBError, "problem": writeProblemError, "catalog": writeCatalogError, "oncall": writeOncallError,
	} {
		rec := httptest.NewRecorder()
		if !fn(rec, httptest.NewRequest("GET", "/x", nil), repo.ErrKBRef) || rec.Code != 404 {
			t.Errorf("%s: ErrKBRef -> %d", name, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	if !writeKBError(rec, httptest.NewRequest("GET", "/x", nil), features.ErrFeatureDisabled) || rec.Code != 403 {
		t.Errorf("kb feature_disabled: %d", rec.Code)
	}
}

func TestAILimitClamp(t *testing.T) {
	for raw, want := range map[string]int{"": 5, "abc": 5, "0": 1, "-3": 1, "7": 7, "20": 20, "99": 20} {
		r := httptest.NewRequest("GET", "/ai/x?limit="+raw, nil)
		if got := aiLimit(r); got != want {
			t.Errorf("limit=%q: got %d want %d", raw, got, want)
		}
	}
}

func TestRequireNoActor(t *testing.T) {
	if err := authz.Require(context.Background(), authz.TicketsRead); !errors.Is(err, authz.ErrNoActor) {
		t.Fatalf("anonymous Require: %v", err)
	}
}
