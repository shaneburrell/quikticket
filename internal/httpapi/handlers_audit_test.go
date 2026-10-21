package httpapi

import (
	"net/http"
	"testing"
)

func TestAuditQueryRejectsJunkCursor(t *testing.T) {
	for _, c := range []string{"zzz-not-a-cursor", "no-pipe", "2026-10-15T00:00:00Z", "2026-10-15T00:00:00Z|not-a-uuid", "|abc"} {
		r, _ := http.NewRequest(http.MethodGet, "/api/v1/audit?cursor="+c, nil)
		if _, err := auditQueryFrom(r); err == nil {
			t.Errorf("cursor %q must be rejected as a bad filter (was a 500)", c)
		}
	}
	// A server-minted cursor must still pass.
	r, _ := http.NewRequest(http.MethodGet, "/api/v1/audit?cursor=2026-10-15T00:00:00.000000001Z|01a135ee-fc85-7341-af0d-5368ebf5e4e7", nil)
	if _, err := auditQueryFrom(r); err != nil {
		t.Errorf("good cursor rejected: %v", err)
	}
}
