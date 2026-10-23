// Package routing assigns work: groups (teams), queues (work buckets), and the
// ordered rule engine that stamps queue/group/assignee onto a ticket inside the
// create transaction. Conditions reuse the workflow guard DSL so admins learn one
// language, not two.
package routing

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Actions is the "then" half of a rule.
type Actions struct {
	Queue    string         `json:"queue,omitempty"`
	Group    string         `json:"group,omitempty"`
	Assign   string         `json:"assign,omitempty"` // group_strategy|round_robin|least_loaded|on_call|lead|keep
	Priority string         `json:"priority,omitempty"`
	Category string         `json:"category,omitempty"`
	Status   string         `json:"status,omitempty"`
	AddTags  []string       `json:"add_tags,omitempty"`
	Comment  string         `json:"comment,omitempty"`
	Fields   map[string]any `json:"fields,omitempty"`
}

// ValidateActions fails rules that name a strategy that does not exist — better a
// rejected write than a rule that silently stops routing.
func ValidateActions(a Actions) error {
	switch strings.ToLower(strings.TrimSpace(a.Assign)) {
	case "", "group_strategy", "round_robin", "least_loaded", "on_call", "lead", "keep":
	default:
		return fmt.Errorf("routing: unknown assign strategy %q", a.Assign)
	}
	if a.Priority != "" && !tickets.ValidLevel(a.Priority) {
		return fmt.Errorf("routing: priority must be one of %s", strings.Join(tickets.Levels, "|"))
	}
	return nil
}

// ParseActions decodes the jsonb blob, tolerating bad JSON as "no actions".
func ParseActions(raw json.RawMessage) Actions {
	var a Actions
	if len(raw) == 0 {
		return a
	}
	_ = json.Unmarshal(raw, &a)
	return a
}

// MarshalActions is used by the upsert API and seeds.
func MarshalActions(a Actions) json.RawMessage {
	b, err := json.Marshal(a)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// OnCall is the v1 rotation stored in groups.on_call:
// {"users":["id1","id2"],"rotate":"daily|weekly","anchor":"2026-01-05"}
type OnCall struct {
	Users  []string `json:"users"`
	Rotate string   `json:"rotate"`
	Anchor string   `json:"anchor"`
}

// CurrentOnCall picks who is on call now by stepping whole rotation periods from a
// fixed anchor. Pure function: unit-testable across DST and month boundaries.
func CurrentOnCall(raw json.RawMessage, now time.Time) string {
	var oc OnCall
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &oc)
	}
	if len(oc.Users) == 0 {
		return ""
	}
	anchor, err := time.Parse("2006-01-02", oc.Anchor)
	if err != nil {
		anchor = time.Unix(0, 0).UTC()
	}
	anchor = anchor.UTC()
	nowU := now.UTC()
	var periods int64
	switch strings.ToLower(oc.Rotate) {
	case "daily":
		periods = int64(nowU.Sub(anchor).Hours() / 24)
	case "weekly", "":
		periods = int64(nowU.Sub(anchor).Hours() / 24 / 7)
	default:
		periods = int64(nowU.Sub(anchor).Hours() / 24 / 7)
	}
	if periods < 0 {
		periods = 0
	}
	return oc.Users[int(periods%int64(len(oc.Users)))]
}

// Snapshot builds the guard view of a ticket: bare fields plus custom.* lookups.
func Snapshot(tkt repo.Ticket) tickets.Snapshot {
	return SnapshotAt(tkt, time.Time{})
}

// SnapshotAt builds the guard view of a ticket with an optional reference clock
// so older_than_hours conditions are deterministic in tests.
func SnapshotAt(tkt repo.Ticket, now time.Time) tickets.Snapshot {
	custom := map[string]any{}
	if len(tkt.CustomFields) > 0 {
		_ = json.Unmarshal(tkt.CustomFields, &custom)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	createdAge := fmt.Sprintf("%.2f", now.Sub(tkt.CreatedAt).Hours())
	updatedAge := fmt.Sprintf("%.2f", now.Sub(tkt.UpdatedAt).Hours())
	return tickets.Snapshot{
		Ticket: map[string]string{
			"id":              tkt.ID,
			"type":            tkt.TypeName,
			"status":          tkt.Status,
			"number":          tkt.Number,
			"title":           tkt.Title,
			"description":     tkt.Description,
			"impact":          tkt.Impact,
			"urgency":         tkt.Urgency,
			"priority":        tkt.Priority,
			"category":        tkt.Category,
			"subcategory":     tkt.Subcategory,
			"source":          tkt.Source,
			"tags":            strings.Join(tkt.Tags, ","),
			"requester_id":    deref(tkt.RequesterID),
			"assignee_id":     deref(tkt.AssigneeID),
			"queue_id":        tkt.QueueID,
			"group_id":        tkt.GroupID,
			"status_category": tkt.StatusCategory,
			"created_at":      createdAge,
			"updated_at":      updatedAge,
		},
		Custom: custom,
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// AssigneeSet reports whether the ticket already has someone working it.
func AssigneeSet(id *string) bool {
	return id != nil && strings.TrimSpace(*id) != ""
}

// AssignStrategy decides whether a matched rule should pick an assignee.
// An empty assign action does not assign. group_strategy adopts the group's
// own strategy. keep and manual assign nobody.
func AssignStrategy(assign, groupStrategy string) (string, bool) {
	strategy := strings.ToLower(strings.TrimSpace(assign))
	if strategy == "" || strategy == "keep" {
		return "keep", false
	}
	if strategy == "group_strategy" {
		strategy = strings.ToLower(strings.TrimSpace(groupStrategy))
		if strategy == "" || strategy == "manual" || strategy == "keep" {
			return "keep", false
		}
	}
	return strategy, true
}
