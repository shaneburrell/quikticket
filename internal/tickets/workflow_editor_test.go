package tickets

import (
	"errors"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestNormalizeWorkflowToken(t *testing.T) {
	cases := []struct {
		in       string
		fieldKey bool
		want     string
		ok       bool
	}{
		{in: "On Hold", want: "on_hold", ok: true},
		{in: "in-progress", want: "in-progress", ok: true},
		{in: "in-progress", fieldKey: true, want: "in_progress", ok: true},
		{in: "vendor ref", fieldKey: true, want: "vendor_ref", ok: true},
		{in: "a", ok: false},
		{in: "1site", fieldKey: true, ok: false},
		{in: "", ok: false},
		{in: "has space", want: "has_space", ok: true},
	}
	for _, c := range cases {
		got, err := normalizeWorkflowToken(c.in, c.fieldKey)
		if c.ok {
			if err != nil || got != c.want {
				t.Errorf("normalize %q field=%v: got %q %v, want %q", c.in, c.fieldKey, got, err, c.want)
			}
			continue
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("normalize %q field=%v: got %v, want ErrInvalid", c.in, c.fieldKey, err)
		}
	}
	for _, bad := range []string{"", "nope", "resolved "} {
		if bad == "resolved " {
			got, err := normalizeWorkflowCategory(bad)
			if err != nil || got != "resolved" {
				t.Fatalf("category %q: %q %v", bad, got, err)
			}
			continue
		}
		if _, err := normalizeWorkflowCategory(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("category %q: %v", bad, err)
		}
	}
	if workflowStatusLabel("on_hold") != "On hold" {
		t.Fatalf("label: %s", workflowStatusLabel("on_hold"))
	}
}

func TestNormalizeTransitionPermission(t *testing.T) {
	for in, want := range map[string]string{
		"":                  authz.TicketsTransition,
		"  ":                authz.TicketsTransition,
		authz.TicketsUpdate: authz.TicketsUpdate,
		" Change:Approve ":  authz.ChangeApprove,
	} {
		got, err := normalizeTransitionPermission(in)
		if err != nil || got != want {
			t.Errorf("permission %q: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"tickets:approve", "tickets", "*", "tickets:update extra"} {
		if _, err := normalizeTransitionPermission(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("permission %q: %v, want ErrInvalid", bad, err)
		}
	}
}

func TestCanonicalRequiredFields(t *testing.T) {
	defs := []repo.FieldDef{{Key: "review_result"}, {Key: "site"}}

	got, err := canonicalRequiredFields([]string{
		"review_result", "custom.review_result", "Review Result", "assignee",
		"assignee_id", "custom.resolution_code", " Site ", "category",
	}, defs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"custom.review_result", "assignee_id", "custom.resolution_code", "custom.site", "category"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("canonical: %v, want %v", got, want)
	}

	empty, err := canonicalRequiredFields(nil, defs)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("nil input must become an empty, non-nil slice: %#v %v", empty, err)
	}
	for _, bad := range []string{"not_a_field", "custom.", "custom.1x", "custom.a", ""} {
		if _, err := canonicalRequiredFields([]string{bad}, defs); !errors.Is(err, ErrInvalid) {
			t.Errorf("required field %q: %v, want ErrInvalid", bad, err)
		}
	}
}

// Rows written before canonicalization hold bare keys; the guard must still
// bind them to the custom field rather than dead-ending the edge.
func TestMissingFieldsBindsBareCustomKeys(t *testing.T) {
	set := Snapshot{
		Ticket: map[string]string{"category": ""},
		Custom: map[string]any{"review_result": "Pass", "category": "shadow"},
	}
	for _, name := range []string{"review_result", "custom.review_result"} {
		if got := MissingFields([]string{name}, set); len(got) != 0 {
			t.Errorf("%s should be satisfied by the custom value: %v", name, got)
		}
	}
	if got := MissingFields([]string{"category"}, set); len(got) != 1 {
		t.Errorf("a column name must not fall back to a same-named custom value: %v", got)
	}
	unset := Snapshot{Ticket: map[string]string{}, Custom: map[string]any{"review_result": ""}}
	if got := MissingFields([]string{"review_result", "custom.review_result"}, unset); len(got) != 2 {
		t.Errorf("blank custom value must count as missing: %v", got)
	}
}

func TestWorkflowEditorKeepsSeed(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	agent := e.as("agent")

	if _, err := e.svc.AddWorkflowStatus(agent, WorkflowStatusInput{
		Type: "incident", Name: "on_hold", Category: "pending",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent status: %v", err)
	}
	if _, err := e.svc.AddWorkflowField(agent, WorkflowFieldInput{
		Type: "incident", Key: "vendor_ref", Label: "Vendor ref",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent field: %v", err)
	}
	if _, err := e.svc.AddWorkflowTransition(agent, WorkflowTransitionInput{
		Type: "incident", From: "new", To: "pending",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent transition: %v", err)
	}

	before := incidentSchema(t, e)
	seedEdges := len(before.Transitions)
	if before.Default != "new" {
		t.Fatalf("seed default: %s", before.Default)
	}

	st, err := e.svc.AddWorkflowStatus(admin, WorkflowStatusInput{
		Type: "incident", Name: "On Hold", Category: "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "on_hold" || st.Label != "On hold" || st.Category != "pending" || st.IsDefault || st.IsFinal {
		t.Fatalf("status %+v", st)
	}
	if _, err := e.svc.AddWorkflowStatus(admin, WorkflowStatusInput{
		Type: "incident", Name: "on_hold", Category: "open",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate status: %v", err)
	}
	if _, err := e.svc.AddWorkflowStatus(admin, WorkflowStatusInput{
		Type: "incident", Name: "weird", Category: "frozen",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad category: %v", err)
	}

	withdrawn, err := e.svc.AddWorkflowStatus(admin, WorkflowStatusInput{
		Type: "incident", Name: "withdrawn", Category: "canceled",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !withdrawn.IsFinal || withdrawn.IsDefault {
		t.Fatalf("terminal status should be final and not the default: %+v", withdrawn)
	}

	field, err := e.svc.AddWorkflowField(admin, WorkflowFieldInput{
		Type: "incident", Key: "Vendor Ref", Label: "Vendor reference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if field.Key != "vendor_ref" || field.Kind != "text" || field.Label != "Vendor reference" {
		t.Fatalf("field %+v", field)
	}
	if _, err := e.svc.AddWorkflowField(admin, WorkflowFieldInput{
		Type: "incident", Key: "site", Label: "Another site",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("global key collision: %v", err)
	}
	if _, err := e.svc.AddWorkflowField(admin, WorkflowFieldInput{
		Type: "incident", Key: "ok_key", Label: "  ",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank label: %v", err)
	}

	// A new optional field must not block the create path the seed relies on.
	born := e.create(admin, CreateInput{Type: "incident", Title: "still opens cleanly"})
	if born.Status != "new" {
		t.Fatalf("create status: %s", born.Status)
	}

	edge, err := e.svc.AddWorkflowTransition(admin, WorkflowTransitionInput{
		Type: "incident", From: "new", To: "on_hold",
	})
	if err != nil {
		t.Fatal(err)
	}
	if edge.From != "new" || edge.To != "on_hold" || !strings.Contains(edge.Label, "On hold") {
		t.Fatalf("edge %+v", edge)
	}
	if _, err := e.svc.AddWorkflowTransition(admin, WorkflowTransitionInput{
		Type: "incident", From: "new", To: "on_hold",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate edge: %v", err)
	}
	if _, err := e.svc.AddWorkflowTransition(admin, WorkflowTransitionInput{
		Type: "incident", From: "new", To: "not_a_status",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dangling edge: %v", err)
	}
	if _, err := e.svc.AddWorkflowTransition(admin, WorkflowTransitionInput{
		Type: "incident", From: "new", To: "new",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self edge: %v", err)
	}

	moved, _, err := e.svc.Transition(admin, born.Number, TransitionInput{To: "on_hold"})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Status != "on_hold" {
		t.Fatalf("moved status: %s", moved.Status)
	}

	// The shipped start-work edge is still there and still works.
	other := e.create(admin, CreateInput{Type: "incident", Title: "seeded path still works"})
	started, _, err := e.svc.Transition(admin, other.Number, TransitionInput{To: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != "in_progress" {
		t.Fatalf("seeded transition: %s", started.Status)
	}

	after := incidentSchema(t, e)
	if after.Default != "new" {
		t.Fatalf("default changed to %s", after.Default)
	}
	if len(after.Transitions) != seedEdges+1 {
		t.Fatalf("edges: before %d after %d", seedEdges, len(after.Transitions))
	}
	if !hasEdge(before.Transitions, "new", "in_progress") || !hasEdge(after.Transitions, "new", "in_progress") {
		t.Fatal("seeded new → in_progress edge disappeared")
	}
	if !hasEdge(after.Transitions, "new", "on_hold") {
		t.Fatal("new edge missing from schema")
	}
	for _, want := range []string{"new", "in_progress", "pending", "resolved", "closed", "on_hold", "withdrawn"} {
		if !hasStatus(after.Statuses, want) {
			t.Fatalf("missing status %s", want)
		}
	}
	var vendor *repo.FieldDef
	for i := range after.Fields {
		if after.Fields[i].Key == "vendor_ref" {
			vendor = &after.Fields[i]
		}
	}
	if vendor == nil || vendor.RequiredOnCreate || vendor.Kind != "text" {
		t.Fatalf("vendor field in schema: %+v", vendor)
	}
}

func incidentSchema(t *testing.T, e *env) SchemaType {
	t.Helper()
	schema, err := e.svc.Schema(e.as("admin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range schema {
		if typ.Name == "incident" {
			return typ
		}
	}
	t.Fatal("incident type missing")
	return SchemaType{}
}

func hasEdge(edges []repo.Transition, from, to string) bool {
	for _, e := range edges {
		if e.FromStatus == from && e.ToStatus == to {
			return true
		}
	}
	return false
}

func hasStatus(statuses []repo.Status, name string) bool {
	for _, s := range statuses {
		if s.Name == name {
			return true
		}
	}
	return false
}
