package notify

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Day 11: outbound webhooks must not turn quikticket into an SSRF proxy.
// Upsert validation catches the honest mistakes; the dial guard catches the
// adversarial ones (DNS names pointing inward, literal internal IPs).

func TestValidateWebhookURL(t *testing.T) {
	cases := []struct {
		url       string
		allowPriv bool
		wantErr   string
	}{
		{"https://hooks.example.com/x", false, ""},
		{"http://203.0.113.7:8080/hook", false, ""},
		{"ftp://example.com", false, "http:// or https://"},
		{"https://user:pw@example.com", false, "credentials"},
		{"https:///nohost", false, "host"},
		{"http://127.0.0.1:9/hook", false, "private or reserved"},
		{"http://169.254.169.254/latest/meta-data", false, "private or reserved"},
		{"http://10.1.2.3/hook", false, "private or reserved"},
		{"http://100.64.1.2/hook", false, "private or reserved"}, // CGNAT
		{"http://[::1]/hook", false, "private or reserved"},
		{"http://localhost:9/hook", false, "reserved"},
		{"http://mydb.internal/hook", false, "reserved"},
		// dev escape hatch accepts all of it
		{"http://127.0.0.1:9/hook", true, ""},
		{"http://169.254.169.254/", true, ""},
	}
	for _, c := range cases {
		err := ValidateWebhookURL(c.url, c.allowPriv)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("ValidateWebhookURL(%q, allow=%v): unexpected %v", c.url, c.allowPriv, err)
		case c.wantErr != "" && err == nil:
			t.Errorf("ValidateWebhookURL(%q, allow=%v): want %q, got nil", c.url, c.allowPriv, c.wantErr)
		case c.wantErr != "" && err != nil && !strings.Contains(err.Error(), c.wantErr):
			t.Errorf("ValidateWebhookURL(%q): got %v, want %q", c.url, err, c.wantErr)
		}
	}
}

func TestSSRFGuardedClientRefusesPrivateTargets(t *testing.T) {
	c := ssrfGuardedClient(false)
	for _, url := range []string{
		"http://127.0.0.1:1/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:1/hook", // exercises the resolver path
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Errorf("dial to %s succeeded; guard is not applied", url)
			continue
		}
		// The refusal must come from the guard, not a generic connection error.
		if !strings.Contains(err.Error(), "private or reserved") {
			t.Errorf("dial %s: want guard refusal, got %v", url, err)
		}
	}
}
