package tickets

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestPriorityMatrixMatchesITSMDefaults(t *testing.T) {
	m := DefaultMatrix()
	cases := []struct {
		impact, urgency Level
		want            Level
	}{
		{Critical, Critical, Critical},
		{Critical, Low, High},
		{High, High, High},
		{High, Low, Medium},
		{Medium, Critical, High},
		{Medium, Low, Low},
		{Low, Critical, Medium},
		{Low, Low, Low},
	}
	for _, c := range cases {
		if got := m.Compute(c.impact, c.urgency); got != c.want {
			t.Errorf("Compute(%s,%s) = %s, want %s", c.impact, c.urgency, got, c.want)
		}
	}
}

func TestMatrixOverrideDoesNotLeakIntoDefaults(t *testing.T) {
	m := DefaultMatrix()
	m.Set(Low, Low, Critical)
	if got := m.Compute(Low, Low); got != Critical {
		t.Fatalf("override not applied: %s", got)
	}
	if got := DefaultMatrix().Compute(Low, Low); got != Low {
		t.Errorf("package defaults were mutated: %s", got)
	}
}

func TestParseMatrixAcceptsTenantOverrideAndIgnoresGarbage(t *testing.T) {
	m := ParseMatrix(json.RawMessage(`{"high":{"low":"critical"},"bogus":{"x":"y"}}`))
	if got := m.Compute(High, Low); got != Critical {
		t.Errorf("override ignored: %s", got)
	}
	if got := m.Compute(Low, Low); got != Low {
		t.Errorf("unrelated cell changed: %s", got)
	}
	// Garbage must not take down ticket creation.
	for _, bad := range []string{"", "null", "{", "[]", `{"high": 3}`} {
		if got := ParseMatrix(json.RawMessage(bad)).Compute(Medium, Medium); got != Medium {
			t.Errorf("ParseMatrix(%q) should fall back to defaults, got %s", bad, got)
		}
	}
}

func TestConditionsEvaluateAgainstSnapshot(t *testing.T) {
	snap := Snapshot{
		Ticket: map[string]string{"status": "in_progress", "priority": "high", "assignee_id": "u1", "category": ""},
		Custom: map[string]any{"resolution_code": "fully_resolved", "cost": float64(1200), "urgent": true},
	}
	ok := []Condition{
		{Field: "assignee_id", Op: "set"},
		{Field: "category", Op: "empty"},
		{Field: "priority", Op: "in", Value: []any{"high", "critical"}},
		{Field: "priority", Op: "eq", Value: "HIGH"},
		{Field: "custom.resolution_code", Op: "ne", Value: "duplicate"},
		{Field: "custom.cost", Op: "set"},
	}
	for _, c := range ok {
		if pass, why := c.Evaluate(snap); !pass {
			t.Errorf("%+v should hold, got %q", c, why)
		}
	}

	bad := []struct {
		cond Condition
		want string
	}{
		{Condition{Field: "category", Op: "set"}, "category must be set"},
		{Condition{Field: "assignee_id", Op: "empty"}, "assignee_id must be empty"},
		{Condition{Field: "priority", Op: "in", Value: []any{"low"}}, `priority must be one of [low] (currently "high")`},
		{Condition{Field: "custom.missing", Op: "set"}, "custom.missing must be set"},
	}
	for _, b := range bad {
		if pass, why := b.cond.Evaluate(snap); pass || why != b.want {
			t.Errorf("%+v → pass=%v why=%q, want %q", b.cond, pass, why, b.want)
		}
	}
}

func TestValidateConditionsRejectsUnrunnableGuards(t *testing.T) {
	if err := ValidateConditions(nil); err != nil {
		t.Fatalf("no conditions should be valid: %v", err)
	}
	if err := ValidateConditions([]Condition{{Field: "priority", Op: "in", Value: []any{"low"}}}); err != nil {
		t.Fatalf("well formed guard rejected: %v", err)
	}
	for _, bad := range [][]Condition{
		{{Field: "", Op: "set"}},
		{{Field: "priority", Op: "sounds_good"}},
		{{Field: "priority", Op: "in", Value: "low"}},
	} {
		if err := ValidateConditions(bad); err == nil {
			t.Errorf("ValidateConditions(%v) should fail", bad)
		}
	}
}

func TestUnmarshalConditionsToleratesCorruptRows(t *testing.T) {
	if got := UnmarshalConditions(json.RawMessage(`not json`)); len(got) != 0 {
		t.Errorf("corrupt conditions should read as none, got %v", got)
	}
	round := MarshalConditions([]Condition{{Field: "assignee_id", Op: "set"}})
	back := UnmarshalConditions(round)
	if len(back) != 1 || back[0].Field != "assignee_id" || back[0].Op != "set" {
		t.Errorf("round trip lost data: %s → %v", round, back)
	}
}

func TestParseConditionsRejectsMalformedInput(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(` `), json.RawMessage(`null`), json.RawMessage(`[]`)} {
		got, err := ParseConditions(raw)
		if err != nil || len(got) != 0 {
			t.Fatalf("ParseConditions(%q) = %v, %v; want empty", raw, got, err)
		}
	}
	if _, err := ParseConditions(json.RawMessage(`not json`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed conditions should return ErrInvalid, got %v", err)
	}
	got, err := ParseConditions(json.RawMessage(`[{"field":"priority","op":"eq","value":"high"}]`))
	if err != nil || len(got) != 1 || got[0].Field != "priority" {
		t.Fatalf("valid conditions = %v, %v", got, err)
	}
}

func TestMissingFieldsAcceptsShortAndColumnNames(t *testing.T) {
	snap := Snapshot{Ticket: map[string]string{"assignee_id": "u1"}}
	if got := MissingFields([]string{"assignee_id"}, snap); len(got) != 0 {
		t.Errorf("assignee is set: %v", got)
	}
	if got := MissingFields([]string{"assignee"}, snap); len(got) != 0 {
		t.Errorf("short name should match the _id column: %v", got)
	}
	missing := MissingFields([]string{"custom.resolution_code", "category"}, snap)
	if len(missing) != 2 {
		t.Errorf("both should be missing, got %v", missing)
	}
}

func TestSnapshotStringifiesCustomValues(t *testing.T) {
	snap := Snapshot{Custom: map[string]any{"n": float64(7), "b": true, "s": "x", "nil": nil}}
	for field, want := range map[string]string{"custom.n": "7", "custom.b": "true", "custom.s": "x", "custom.nil": ""} {
		if got, _ := snap.Field(field); got != want {
			t.Errorf("Field(%s) = %q, want %q", field, got, want)
		}
	}
}

func TestValidLevel(t *testing.T) {
	for _, good := range Levels {
		if !ValidLevel(good) {
			t.Errorf("%s should be valid", good)
		}
	}
	for _, bad := range []string{"", "Moderate", "p1", "CRITICAL"} {
		if ValidLevel(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

// fieldDefs is a compact way to build definitions in tests.
func fieldDefs(defs ...repo.FieldDef) []repo.FieldDef { return defs }
