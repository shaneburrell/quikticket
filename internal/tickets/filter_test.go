package tickets

import (
	"net/url"
	"testing"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestParseFilterCompilesQueryStrings(t *testing.T) {
	q := url.Values{}
	q.Set("q", "  vpn trouble  ")
	q.Add("status", "new, in_progress")
	q.Add("status", "resolved")
	q.Set("priority", "high")
	q.Set("tag", "vpn")
	q.Set("assignee", "me")
	q.Set("created_after", "2026-10-01")
	q.Set("sort", "bogus_column")
	q.Set("limit", "500")
	q.Set("open", "true")

	f, err := ParseFilter(FilterParams{Raw: q, ViewerID: "u-me"})
	if err != nil {
		t.Fatalf("ParseFilter: %v", err)
	}
	if f.Text != "vpn trouble" {
		t.Errorf("text not trimmed: %q", f.Text)
	}
	if len(f.Statuses) != 3 || f.Statuses[0] != "new" {
		t.Errorf("statuses should merge repeated and comma-separated values: %v", f.Statuses)
	}
	if f.AssigneeID != "u-me" {
		t.Errorf("assignee=me should resolve to the viewer: %q", f.AssigneeID)
	}
	if f.Sort != "created_at" {
		t.Errorf("unknown sort must fall back, got %q", f.Sort)
	}
	if f.Limit != MaxLimit {
		t.Errorf("limit should clamp to %d, got %d", MaxLimit, f.Limit)
	}
	if !f.OpenOnly {
		t.Error("open=true should set OpenOnly")
	}
	if f.CreatedAfter == nil || !f.CreatedAfter.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("created_after not parsed: %v", f.CreatedAfter)
	}
}

func TestParseFilterRejectsNonsense(t *testing.T) {
	cases := []url.Values{
		{"priority": {"urgent"}},
		{"limit": {"0"}},
		{"limit": {"abc"}},
		{"created_after": {"last tuesday"}},
		// The columns are uuid; junk here used to become a 500 via the cast.
		{"assignee": {"u9"}},
		{"assignee": {"not-a-uuid"}},
		{"requester": {"someone@nowhere"}},
	}
	for _, q := range cases {
		if _, err := ParseFilter(FilterParams{Raw: q}); err == nil {
			t.Errorf("expected an error for %v", q)
		}
	}
}

func TestParseFilterAssigneeAndRequesterForms(t *testing.T) {
	f, err := ParseFilter(FilterParams{Raw: url.Values{"assignee": {"none"}}, ViewerID: "u1"})
	if err != nil || !f.AssigneeNone {
		t.Errorf("assignee=none: %+v err=%v", f, err)
	}
	f, _ = ParseFilter(FilterParams{Raw: url.Values{"requester": {"me"}}, ViewerID: "u1"})
	if f.RequesterID != "u1" {
		t.Errorf("requester=me: %+v", f)
	}
	f, err = ParseFilter(FilterParams{Raw: url.Values{"assignee": {"01a135ee-fc85-7341-af0d-5368ebf5e4e7"}}, ViewerID: "u1"})
	if err != nil || f.AssigneeID != "01a135ee-fc85-7341-af0d-5368ebf5e4e7" {
		t.Errorf("explicit assignee: %+v err=%v", f, err)
	}
}

func TestOwnOnlyFollowsTheAssignPermission(t *testing.T) {
	requester := tenant.Actor{UserID: "u1", Role: tenant.RoleRequester}
	agent := tenant.Actor{UserID: "u2", Role: tenant.RoleAgent}
	readonly := tenant.Actor{UserID: "u3", Role: tenant.RoleReadonly}

	if !OwnOnlyFor(requester, authz.GrantFor(requester, nil)) {
		t.Error("requesters must be scoped to their own tickets")
	}
	if OwnOnlyFor(agent, authz.GrantFor(agent, nil)) {
		t.Error("agents work the shared queue")
	}
	if OwnOnlyFor(readonly, authz.GrantFor(readonly, nil)) {
		t.Error("readonly auditors read the whole queue")
	}

	// A manager token scoped down to tickets:read loses the queue-wide view: scopes
	// narrow everything, including visibility.
	scoped := tenant.Actor{UserID: "u4", Role: tenant.RoleManager, Scopes: []string{authz.TicketsRead}}
	if !OwnOnlyFor(scoped, authz.GrantFor(scoped, nil)) {
		t.Error("a token without tickets:assign should not see other people's tickets")
	}
}

func TestCursorRoundTrips(t *testing.T) {
	enc := EncodeCursor(Cursor{Value: "2026-10-11T00:00:00Z", ID: "abc"})
	v, id, err := DecodeCursor(enc)
	if err != nil || v != "2026-10-11T00:00:00Z" || id != "abc" {
		t.Errorf("round trip failed: %q %q %v", v, id, err)
	}
	for _, bad := range []string{"", "!!!", "e30", EncodeCursor(Cursor{})} {
		if _, _, err := DecodeCursor(bad); err == nil {
			t.Errorf("cursor %q should be rejected", bad)
		}
	}
}

func TestParseTimeAcceptsDateAndTimestamp(t *testing.T) {
	d, err := ParseTime("2026-10-11")
	if err != nil || d.Format("2006-01-02") != "2026-10-11" {
		t.Errorf("date: %v %v", d, err)
	}
	ts, err := ParseTime("2026-10-11T13:45:30Z")
	if err != nil || ts.Hour() != 13 {
		t.Errorf("timestamp: %v %v", ts, err)
	}
	if _, err := ParseTime("nope"); err == nil {
		t.Error("garbage should fail")
	}
}
