package tickets

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// SortFields are the sortable columns. Anything else silently sorts by created_at so a
// typo in a bookmark cannot become an SQL problem.
var SortFields = []string{"created_at", "updated_at", "number", "priority", "title", "sla_due"}

// DefaultLimit is the page size when the caller does not ask.
const DefaultLimit = 25

// MaxLimit bounds a page so `?limit=1000000` cannot turn into an OOM.
const MaxLimit = 200

// FilterParams is the parsed query string. It is separate from repo.TicketFilter so the
// HTTP/MCP surface can stay dumb and the rules stay here.
type FilterParams struct {
	Raw url.Values
	// ViewerID is substituted for "me" in assignee/requester filters.
	ViewerID string
	// OwnOnly restricts results to tickets the viewer opened or follows. The service sets
	// it for roles that may not browse the whole queue (requesters).
	OwnOnly bool
	Now     time.Time
}

// ParseFilter compiles query values into a repository filter. Unknown keys are ignored
// rather than rejected so clients can send extra context (frontend state) freely.
func ParseFilter(p FilterParams) (repo.TicketFilter, error) {
	q := p.Raw
	f := repo.TicketFilter{
		Statuses:   list(q, "status"),
		Priorities: list(q, "priority"),
		Urgencies:  list(q, "urgency"),
		Types:      list(q, "type"),
		Categories: list(q, "category"),
		Tags:       list(q, "tag"),
		Text:       strings.TrimSpace(q.Get("q")),
		Queue:      strings.TrimSpace(q.Get("queue")),
		Group:      strings.TrimSpace(q.Get("group")),
		OpenOnly:   strings.EqualFold(q.Get("open"), "true") || strings.EqualFold(q.Get("open"), "1"),
		Sort:       q.Get("sort"),
		Desc:       !strings.EqualFold(q.Get("dir"), "asc"),
	}
	if f.Sort == "" {
		f.Sort = "created_at"
	}
	if !contains(SortFields, f.Sort) {
		f.Sort = "created_at"
	}
	for _, v := range f.Priorities {
		if !ValidLevel(v) {
			return f, fmt.Errorf("invalid priority %q", v)
		}
	}
	if len(f.Types) > 0 {
		// Types are user-supplied names; the repository only compares them to ticket_types.name.
		f.Types = normalizeNames(f.Types)
	}

	switch a := q.Get("assignee"); a {
	case "":
	case "me":
		f.AssigneeID = p.ViewerID
	case "none", "unassigned":
		f.AssigneeNone = true
	default:
		// The column is uuid: a junk value must be a 400 here, not a
		// ::uuid cast failure surfacing as a 500.
		if _, err := uuid.Parse(a); err != nil {
			return f, fmt.Errorf("invalid assignee %q", a)
		}
		f.AssigneeID = a
	}
	switch r := q.Get("requester"); r {
	case "":
	case "me":
		f.RequesterID = p.ViewerID
	default:
		if _, err := uuid.Parse(r); err != nil {
			return f, fmt.Errorf("invalid requester %q", r)
		}
		f.RequesterID = r
	}
	if p.OwnOnly {
		f.ParticipantID = p.ViewerID
	}
	if strings.EqualFold(q.Get("inbox"), "true") {
		f.InboxFor = p.ViewerID
	}

	for key, dst := range map[string]**time.Time{
		"created_after":  &f.CreatedAfter,
		"created_before": &f.CreatedBefore,
		"updated_after":  &f.UpdatedAfter,
		"updated_before": &f.UpdatedBefore,
	} {
		if raw := strings.TrimSpace(q.Get(key)); raw != "" {
			t, err := ParseTime(raw)
			if err != nil {
				return f, fmt.Errorf("invalid %s: %w", key, err)
			}
			*dst = &t
		}
	}

	f.Limit = DefaultLimit
	if raw := q.Get("limit"); raw != "" {
		var n int
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n < 1 {
			return f, fmt.Errorf("invalid limit %q", raw)
		}
		if n > MaxLimit {
			n = MaxLimit
		}
		f.Limit = n
	}
	if c := q.Get("cursor"); c != "" {
		v, id, err := DecodeCursor(c)
		if err != nil {
			return f, err
		}
		f.CursorValue, f.CursorID = v, id
	}
	return f, nil
}

// OwnOnlyFor decides whose tickets a caller may see. Staff (anyone holding
// tickets:read_all) browse the whole queue; end users see only what they opened or follow.
// A restricted caller asking for someone else's ticket gets the same answer as a
// nonexistent ticket, so nothing leaks either way.
func OwnOnlyFor(actor tenant.Actor, grant authz.Grant) bool {
	return !grant.Allows(authz.TicketsReadAll)
}

// ParseTime accepts a full RFC3339 timestamp or a bare date (interpreted as UTC midnight),
// which is what humans type into bookmark URLs.
func ParseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or YYYY-MM-DD, got %q", s)
}

// Cursor is the keyset position: the sort value and id of the last row seen.
type Cursor struct {
	Value string `json:"v"`
	ID    string `json:"id"`
}

// EncodeCursor is opaque to clients: they hand it back unchanged.
func EncodeCursor(c Cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reverses EncodeCursor.
func DecodeCursor(s string) (string, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", "", fmt.Errorf("invalid cursor")
	}
	var c Cursor
	if err := json.Unmarshal(b, &c); err != nil || c.ID == "" {
		return "", "", fmt.Errorf("invalid cursor")
	}
	return c.Value, c.ID, nil
}

func list(q url.Values, key string) []string {
	var out []string
	for _, raw := range append(q[key], strings.Split(q.Get(key), ",")...) {
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func normalizeNames(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.ToLower(strings.TrimSpace(s)))
	}
	return out
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
