// Package tickets is the incident / service request / problem core: the aggregate,
// its workflow engine, the filter DSL, and the rules REST and MCP both call.
//
// Nothing in here builds SQL (that is internal/repo) and nothing inspects HTTP. Every
// exported method authorizes itself through internal/authz, which is what lets MCP and
// REST share one path without either of them being able to skip a check.
package tickets

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Level is an impact, urgency or priority value. Four levels keeps the matrix legible
// and matches what enterprise ITSM admins expect.
type Level string

const (
	Critical Level = "critical"
	High     Level = "high"
	Medium   Level = "medium"
	Low      Level = "low"
)

// Levels lists the valid values in descending order.
var Levels = []string{string(Critical), string(High), string(Medium), string(Low)}

// ValidLevel reports whether s names a priority-ish value.
func ValidLevel(s string) bool {
	for _, l := range Levels {
		if s == l {
			return true
		}
	}
	return false
}

// defaultMatrix is the standard ITIL impact × urgency grid. Tenants may override it
// through tenants.settings->'priority_matrix' (same shape: impact → urgency → priority).
var defaultMatrix = map[Level]map[Level]Level{
	Critical: {Critical: Critical, High: Critical, Medium: High, Low: High},
	High:     {Critical: Critical, High: High, Medium: Medium, Low: Medium},
	Medium:   {Critical: High, High: Medium, Medium: Medium, Low: Low},
	Low:      {Critical: Medium, High: Medium, Medium: Low, Low: Low},
}

// Matrix computes a priority from impact and urgency, with an optional tenant override.
type Matrix struct {
	grid map[Level]map[Level]Level
}

// DefaultMatrix returns a copy of the built-in grid. Callers may tweak the copy; the
// package-level defaults are never aliased, so one tenant's override cannot leak.
func DefaultMatrix() Matrix {
	m := Matrix{grid: make(map[Level]map[Level]Level, len(defaultMatrix))}
	for impact, row := range defaultMatrix {
		cp := make(map[Level]Level, len(row))
		for urgency, prio := range row {
			cp[urgency] = prio
		}
		m.grid[impact] = cp
	}
	return m
}

// ParseMatrix decodes a tenant override, ignoring malformed entries and falling back to
// the defaults for anything missing. A bad setting must never block ticket creation.
func ParseMatrix(raw json.RawMessage) Matrix {
	m := DefaultMatrix()
	if len(raw) == 0 || string(raw) == "null" {
		return m
	}
	var override map[string]map[string]string
	if err := json.Unmarshal(raw, &override); err != nil {
		return m
	}
	for impact, row := range override {
		i, u := Level(impact), Level("")
		if _, ok := m.grid[i]; !ok {
			continue
		}
		for urg, prio := range row {
			u = Level(urg)
			p := Level(prio)
			if !ValidLevel(string(u)) || !ValidLevel(string(p)) {
				continue
			}
			m.grid[i][u] = p
		}
	}
	return m
}

// Compute returns the priority for an impact/urgency pair. Unknown inputs degrade to
// medium rather than failing the write.
func (m Matrix) Compute(impact, urgency Level) Level {
	row, ok := m.grid[impact]
	if !ok {
		return Medium
	}
	if p, ok := row[urgency]; ok {
		return p
	}
	return Medium
}

// Set lets tests build unusual grids.
func (m Matrix) Set(impact, urgency, priority Level) { m.grid[impact][urgency] = priority }

// Condition is one workflow guard, stored in ticket_transitions.conditions as a jsonb
// array. Keeping it as data means admins can add guards without a release; keeping the
// evaluator in Go means the rules are unit tested without a database.
//
//	{"field":"assignee_id","op":"set"}
//	{"field":"priority","op":"in","value":["low","medium"]}
//	{"field":"category","op":"eq","value":"network"}
//	{"field":"custom.site","op":"empty"}
type Condition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value,omitempty"`
}

// ParseConditions strictly decodes user-supplied conditions. Empty, null, and
// empty-array payloads all mean no guards; any other malformed JSON is rejected.
func ParseConditions(raw json.RawMessage) ([]Condition, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || text == "[]" {
		return nil, nil
	}
	var out []Condition
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: conditions must be a JSON array: %v", ErrInvalid, err)
	}
	return out, nil
}

// UnmarshalConditions decodes a conditions blob, tolerating bad JSON by treating it as
// "no guards" (a corrupt row should not lock a workflow shut).
func UnmarshalConditions(raw json.RawMessage) []Condition {
	if len(raw) == 0 {
		return nil
	}
	var out []Condition
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// MarshalConditions is the mirror used by the admin API and tests.
func MarshalConditions(cs []Condition) json.RawMessage {
	if len(cs) == 0 {
		return json.RawMessage(`[]`)
	}
	b, err := json.Marshal(cs)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return b
}

// ValidateConditions rejects guards the evaluator cannot run, so a bad admin edit fails
// at write time instead of silently never matching.
func ValidateConditions(cs []Condition) error {
	for i, c := range cs {
		if c.Field == "" {
			return fmt.Errorf("conditions[%d]: field is required", i)
		}
		switch c.Op {
		case "set", "empty", "eq", "ne", "in", "not_in", "contains", "has_tag", "older_than_hours":
		default:
			return fmt.Errorf("conditions[%d]: unknown op %q (want set|empty|eq|ne|in|not_in|contains|has_tag|older_than_hours)", i, c.Op)
		}
		if c.Op == "in" || c.Op == "not_in" {
			if _, ok := stringList(c.Value); !ok {
				return fmt.Errorf("conditions[%d]: op %q needs a list of strings", i, c.Op)
			}
		}
	}
	return nil
}

func stringList(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// Evaluate reports whether every condition holds for the ticket, and names the first one
// that does not so the API can tell the agent what to fix.
func (c Condition) Evaluate(t Snapshot) (bool, string) {
	value, present := t.Field(c.Field)

	switch c.Op {
	case "set":
		if present && value != "" {
			return true, ""
		}
		return false, c.Field + " must be set"
	case "empty":
		if !present || value == "" {
			return true, ""
		}
		return false, c.Field + " must be empty"
	case "eq":
		want, _ := c.Value.(string)
		if strings.EqualFold(value, want) {
			return true, ""
		}
		return false, fmt.Sprintf("%s must be %q (currently %q)", c.Field, want, orNone(value))
	case "ne":
		want, _ := c.Value.(string)
		if !strings.EqualFold(value, want) {
			return true, ""
		}
		return false, fmt.Sprintf("%s must not be %q", c.Field, want)
	case "in", "not_in":
		want, ok := stringList(c.Value)
		if !ok {
			return false, c.Field + ": malformed guard"
		}
		found := false
		for _, w := range want {
			if strings.EqualFold(value, w) {
				found = true
				break
			}
		}
		if c.Op == "in" {
			if found {
				return true, ""
			}
			return false, fmt.Sprintf("%s must be one of [%s] (currently %q)", c.Field, strings.Join(want, ", "), orNone(value))
		}
		if !found {
			return true, ""
		}
		return false, fmt.Sprintf("%s must not be one of [%s]", c.Field, strings.Join(want, ", "))
	case "contains":
		want := strings.ToLower(strings.TrimSpace(stringify(c.Value)))
		if want != "" && strings.Contains(strings.ToLower(value), want) {
			return true, ""
		}
		return false, fmt.Sprintf("%s must contain %q", c.Field, want)
	case "has_tag":
		want := strings.ToLower(strings.TrimSpace(stringify(c.Value)))
		tagsRaw, _ := t.Field("tags")
		for _, tg := range strings.Split(tagsRaw, ",") {
			if strings.EqualFold(strings.TrimSpace(tg), want) && want != "" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("tags must include %q", want)
	case "older_than_hours":
		wantHours, err := strconv.ParseFloat(stringify(c.Value), 64)
		if err != nil {
			return false, c.Field + ": invalid hours threshold"
		}
		curHours, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return false, fmt.Sprintf("%s age unavailable", c.Field)
		}
		if curHours >= wantHours {
			return true, ""
		}
		return false, fmt.Sprintf("%s age (%.1fh) must be >= %.1fh", c.Field, curHours, wantHours)
	}
	return false, "unknown guard op " + c.Op
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// CheckConditions runs every guard and returns the first failure message.
func CheckConditions(cs []Condition, t Snapshot) (string, bool) {
	for _, c := range cs {
		if ok, why := c.Evaluate(t); !ok {
			return why, false
		}
	}
	return "", true
}

// Snapshot is the read-only projection a workflow guard can look at. Fields resolve from
// the ticket itself; "custom.<key>" resolves from custom fields.
type Snapshot struct {
	Ticket map[string]string
	Custom map[string]any
}

// Field resolves a guard's field reference.
func (s Snapshot) Field(name string) (string, bool) {
	if rest, ok := strings.CutPrefix(name, "custom."); ok {
		v, present := s.Custom[rest]
		if !present {
			return "", false
		}
		return stringify(v), true
	}
	v, ok := s.Ticket[name]
	return v, ok && v != ""
}

func stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

// guardColumns maps every bare name a required_fields entry may use for a ticket
// column to the Snapshot.Ticket key it resolves to. Keep it in sync with snapshotOf.
var guardColumns = map[string]string{
	"assignee": "assignee_id", "assignee_id": "assignee_id",
	"requester": "requester_id", "requester_id": "requester_id",
	"priority": "priority", "impact": "impact", "urgency": "urgency",
	"category": "category", "subcategory": "subcategory", "source": "source",
	"status": "status", "type": "type",
}

// MissingFields reports which of the required names are absent. Both the column name
// ("assignee_id") and the short form admins tend to type ("assignee") are accepted, so a
// typo in a workflow row produces a confusing guard instead of a silent dead end. A bare
// name that is not a ticket column resolves as custom.<name>, so editor rows that
// stored "review_result" bind to the same field as "custom.review_result".
func MissingFields(required []string, snap Snapshot) []string {
	isSet := func(name string) bool {
		for _, candidate := range []string{name, name + "_id", strings.TrimSuffix(name, "_id")} {
			if v, ok := snap.Field(candidate); ok && v != "" {
				return true
			}
		}
		if _, column := guardColumns[name]; !column && !strings.HasPrefix(name, "custom.") {
			if v, ok := snap.Field("custom." + name); ok && v != "" {
				return true
			}
		}
		return false
	}
	var missing []string
	for _, r := range required {
		if !isSet(r) {
			missing = append(missing, r)
		}
	}
	sort.Strings(missing)
	return missing
}
