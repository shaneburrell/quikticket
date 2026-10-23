package mcpsrv

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Input and output shapes for the ticket tools. They are explicit rather than a pass-through
// of REST query strings because the JSON schema the SDK generates *is* the documentation an
// agent reads: vague inputs produce vague agents.

type ticketRefIn struct {
	ID string `json:"id" jsonschema:"ticket id (uuid) or human number such as INC-1002"`
}

type searchIn struct {
	Q             string   `json:"q,omitempty" jsonschema:"full text over title, description, number, tags and comments"`
	Status        []string `json:"status,omitempty" jsonschema:"status names to include, e.g. new, in_progress"`
	Priority      []string `json:"priority,omitempty" jsonschema:"critical, high, medium or low"`
	Type          []string `json:"type,omitempty" jsonschema:"ticket type names, e.g. incident"`
	Tag           []string `json:"tag,omitempty" jsonschema:"tickets carrying any of these tags"`
	Assignee      string   `json:"assignee,omitempty" jsonschema:"'me', 'none' for unassigned, or a user id"`
	Queue         string   `json:"queue,omitempty" jsonschema:"queue name, e.g. network-team"`
	Group         string   `json:"group,omitempty" jsonschema:"group name, e.g. Service Desk"`
	Inbox         bool     `json:"inbox,omitempty" jsonschema:"only work assigned to me or in my groups' queues"`
	Requester     string   `json:"requester,omitempty" jsonschema:"'me' or a user id"`
	Open          bool     `json:"open,omitempty" jsonschema:"only tickets that are not resolved or closed"`
	CreatedAfter  string   `json:"created_after,omitempty" jsonschema:"YYYY-MM-DD or RFC3339"`
	CreatedBefore string   `json:"created_before,omitempty" jsonschema:"YYYY-MM-DD or RFC3339"`
	Sort          string   `json:"sort,omitempty" jsonschema:"created_at, updated_at, number, priority or title"`
	Dir           string   `json:"dir,omitempty" jsonschema:"asc or desc (default desc)"`
	Limit         int      `json:"limit,omitempty" jsonschema:"page size, default 25, max 200"`
	Cursor        string   `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page"`
}

// queryValues renders the arguments as the query string the REST list endpoint parses, so
// both surfaces share one filter implementation (and one set of bugs).
func (in searchIn) queryValues() url.Values {
	q := url.Values{}
	addCSV := func(key string, vals []string) {
		if len(vals) > 0 {
			q.Set(key, strings.Join(vals, ","))
		}
	}
	addCSV("status", in.Status)
	addCSV("priority", in.Priority)
	addCSV("type", in.Type)
	addCSV("tag", in.Tag)

	setIf := func(key, val string) {
		if strings.TrimSpace(val) != "" {
			q.Set(key, val)
		}
	}
	setIf("q", in.Q)
	setIf("assignee", in.Assignee)
	setIf("requester", in.Requester)
	setIf("queue", in.Queue)
	setIf("group", in.Group)
	if in.Inbox {
		q.Set("inbox", "true")
	}
	setIf("sort", in.Sort)
	setIf("dir", in.Dir)
	setIf("created_after", in.CreatedAfter)
	setIf("created_before", in.CreatedBefore)
	setIf("cursor", in.Cursor)
	if in.Open {
		q.Set("open", "true")
	}
	if in.Limit > 0 {
		q.Set("limit", strconv.Itoa(in.Limit))
	}
	return q
}

type createIn struct {
	Type        string         `json:"type" jsonschema:"ticket type name from ticket_schema, e.g. incident"`
	Title       string         `json:"title" jsonschema:"short summary of the issue, 3-300 characters"`
	Description string         `json:"description,omitempty" jsonschema:"what is happening, who is affected, what has been tried"`
	Impact      string         `json:"impact,omitempty" jsonschema:"critical, high, medium or low — how much is affected"`
	Urgency     string         `json:"urgency,omitempty" jsonschema:"critical, high, medium or low — how fast it must be fixed"`
	Priority    string         `json:"priority,omitempty" jsonschema:"set explicitly instead of deriving it from impact and urgency"`
	Category    string         `json:"category,omitempty"`
	Subcategory string         `json:"subcategory,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Custom      map[string]any `json:"custom_fields,omitempty" jsonschema:"values for custom fields; keys and allowed values come from ticket_schema"`
	RequesterID string         `json:"requester_id,omitempty" jsonschema:"open on behalf of this user id (needs tickets:assign)"`
	AssigneeID  string         `json:"assignee_id,omitempty" jsonschema:"user id to assign immediately (needs tickets:assign)"`
	Status      string         `json:"status,omitempty" jsonschema:"initial status; defaults to the type's default state"`
	Comment     string         `json:"comment,omitempty" jsonschema:"opening note added in the same call"`
}

type updateIn struct {
	ID              string         `json:"id" jsonschema:"ticket id or number"`
	Title           *string        `json:"title,omitempty"`
	Description     *string        `json:"description,omitempty"`
	Impact          *string        `json:"impact,omitempty" jsonschema:"critical, high, medium or low"`
	Urgency         *string        `json:"urgency,omitempty" jsonschema:"critical, high, medium or low"`
	Priority        *string        `json:"priority,omitempty" jsonschema:"critical, high, medium or low"`
	Category        *string        `json:"category,omitempty"`
	Subcategory     *string        `json:"subcategory,omitempty"`
	Tags            *[]string      `json:"tags,omitempty" jsonschema:"replaces the tag list"`
	Custom          map[string]any `json:"custom_fields,omitempty" jsonschema:"merged into the existing values; a null value clears that key"`
	AssigneeID      *string        `json:"assignee_id,omitempty" jsonschema:"user id, or an empty string to unassign"`
	ExpectedVersion *int           `json:"expected_version,omitempty" jsonschema:"fail if the ticket changed since you read it (optimistic lock)"`
}

type commentIn struct {
	ID         string `json:"id" jsonschema:"ticket id or number"`
	Body       string `json:"body" jsonschema:"the message"`
	Visibility string `json:"visibility,omitempty" jsonschema:"public (default, visible to the requester) or internal (staff work note)"`
}

type transitionIn struct {
	ID              string         `json:"id" jsonschema:"ticket id or number"`
	To              string         `json:"to" jsonschema:"target status name"`
	Comment         string         `json:"comment,omitempty" jsonschema:"why — several transitions refuse to run without it"`
	Visibility      string         `json:"visibility,omitempty" jsonschema:"public (default) or internal for a work note"`
	Fields          map[string]any `json:"fields,omitempty" jsonschema:"fields to set as part of the move, e.g. assignee_id or custom.resolution_code"`
	Confirm         bool           `json:"confirm,omitempty" jsonschema:"must be true for moves that resolve or close a ticket"`
	ExpectedVersion *int           `json:"expected_version,omitempty" jsonschema:"fail if the ticket changed since you read it (optimistic lock); same as If-Match on POST /tickets/{id}/transition"`
}

type withdrawIn struct {
	ID      string `json:"id" jsonschema:"ticket id (uuid) or human number such as REQ-1002"`
	Comment string `json:"comment" jsonschema:"why the request is being withdrawn — required"`
}

type queueIn struct {
	Limit int `json:"limit,omitempty" jsonschema:"max rows per bucket (default 25)"`
}

type bulkIn struct {
	IDs        []string `json:"ids" jsonschema:"ticket ids or numbers, up to 100"`
	AssigneeID string   `json:"assignee_id,omitempty" jsonschema:"assign every ticket to this user id"`
	Unassign   bool     `json:"unassign,omitempty" jsonschema:"clear the assignee instead"`
	Priority   string   `json:"priority,omitempty" jsonschema:"set this priority on every ticket"`
	Status     string   `json:"status,omitempty" jsonschema:"transition every ticket to this status; guards still apply per ticket"`
	Comment    string   `json:"comment,omitempty" jsonschema:"note recorded with each transition"`
	AddTags    []string `json:"add_tags,omitempty" jsonschema:"append these tags"`
}

// --- outputs -------------------------------------------------------------------

type ticketSummaryOut struct {
	ID        string    `json:"id"`
	Number    string    `json:"number"`
	Type      string    `json:"type"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Priority  string    `json:"priority"`
	Impact    string    `json:"impact,omitempty"`
	Urgency   string    `json:"urgency,omitempty"`
	Requester string    `json:"requester,omitempty"`
	Assignee  string    `json:"assignee,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	Category  string    `json:"category,omitempty"`
	Queue     string    `json:"queue,omitempty" jsonschema:"work queue name once routed"`
	Group     string    `json:"group,omitempty" jsonschema:"owning team once routed"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ticketDetailOut struct {
	Ticket          ticketSummaryOut     `json:"ticket"`
	Description     string               `json:"description,omitempty"`
	CustomFields    map[string]any       `json:"custom_fields,omitempty"`
	Timeline        map[string]any       `json:"timestamps,omitempty"`
	Comments        []commentOut         `json:"comments"`
	Links           []linkOut            `json:"links"`
	CanTransitionTo []transitionStateOut `json:"can_transition_to"`
	Applied         *transitionStateOut  `json:"applied,omitempty"`
}

type commentOut struct {
	Author     string    `json:"author,omitempty"`
	Visibility string    `json:"visibility"`
	Kind       string    `json:"kind"`
	Body       string    `json:"body"`
	At         time.Time `json:"at"`
}

type linkOut struct {
	Kind   string `json:"kind"`
	Number string `json:"number"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type transitionStateOut struct {
	To              string   `json:"to"`
	Label           string   `json:"label,omitempty"`
	Allowed         bool     `json:"allowed"`
	Reasons         []string `json:"reasons,omitempty"`
	MissingFields   []string `json:"missing_fields,omitempty"`
	CommentRequired bool     `json:"comment_required,omitempty"`
}

type searchOut struct {
	Count      int                `json:"count"`
	Tickets    []ticketSummaryOut `json:"tickets"`
	NextCursor string             `json:"next_cursor,omitempty"`
	Sort       string             `json:"sort,omitempty"`
}

type queueOut struct {
	OpenForMe  int64              `json:"open_for_me"`
	Assigned   []ticketSummaryOut `json:"assigned_to_me"`
	Requested  []ticketSummaryOut `json:"requested_by_me"`
	Unassigned []ticketSummaryOut `json:"unassigned"`
}

type bulkOut struct {
	Requested int           `json:"requested"`
	Succeeded int           `json:"succeeded"`
	Failed    int           `json:"failed"`
	Items     []bulkItemOut `json:"items"`
}

type bulkItemOut struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type schemaOut struct {
	Types []schemaTypeOut `json:"types"`
}

type schemaTypeOut struct {
	Name          string          `json:"name"`
	Label         string          `json:"label"`
	Prefix        string          `json:"prefix"`
	IsIncident    bool            `json:"is_incident,omitempty"`
	DefaultStatus string          `json:"default_status"`
	Statuses      []statusOut     `json:"statuses"`
	Transitions   []transitionOut `json:"transitions"`
	Fields        []fieldOut      `json:"fields"`
}

type statusOut struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Category string `json:"category"`
	Final    bool   `json:"final,omitempty"`
}

type transitionOut struct {
	From            string   `json:"from"`
	To              string   `json:"to"`
	Label           string   `json:"label"`
	Permission      string   `json:"permission,omitempty"`
	RequiredFields  []string `json:"required_fields,omitempty"`
	CommentRequired bool     `json:"comment_required,omitempty"`
}

type fieldOut struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Kind     string   `json:"kind"`
	Options  []string `json:"options,omitempty"`
	Required bool     `json:"required,omitempty"`
	Help     string   `json:"help,omitempty"`
}
