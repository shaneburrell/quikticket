package tickets

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/shaneburrell/quikticket/internal/repo"
)

// An editor-created required select must not make create impossible: the
// stored options have to decode, and a listed value has to pass.
func TestEditorRequiredSelectAllowsCreate(t *testing.T) {
	opts, err := normalizeWorkflowOptions([]string{"Pass", " Fail ", "Pass"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := repo.WorkflowOptionsJSON(opts)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `[{"value":"Pass","label":"Pass"},{"value":"Fail","label":"Fail"}]` {
		t.Fatalf("stored options: %s", raw)
	}
	def := repo.FieldDef{
		Key: "review_result", Label: "Review result", Kind: "select",
		Options: raw, RequiredOnCreate: true,
	}

	got, err := normalizeCustom([]repo.FieldDef{def}, map[string]any{"review_result": "fail"}, true)
	if err != nil {
		t.Fatalf("create with a listed option: %v", err)
	}
	if got["review_result"] != "Fail" {
		t.Fatalf("canonical value: %v", got["review_result"])
	}
	if _, err := normalizeCustom([]repo.FieldDef{def}, map[string]any{}, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing required select: %v", err)
	}
	if _, err := normalizeCustom([]repo.FieldDef{def}, map[string]any{"review_result": "Maybe"}, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unlisted option: %v", err)
	}
}

func TestSelectOptionsAcceptLegacyAndObjectShapes(t *testing.T) {
	cases := map[string]string{
		"legacy string array": `["Pass","Fail"]`,
		"canonical objects":   `[{"value":"Pass","label":"Pass"},{"value":"Fail"}]`,
		"mixed":               `["Pass",{"value":"Fail","label":"Failed"}]`,
	}
	for name, stored := range cases {
		t.Run(name, func(t *testing.T) {
			def := repo.FieldDef{Key: "review_result", Kind: "select", Options: json.RawMessage(stored)}
			if vals := optionValues(def); len(vals) != 2 || vals[0] != "Pass" || vals[1] != "Fail" {
				t.Fatalf("option values: %v", vals)
			}
			for _, c := range []struct{ in, want string }{{"pass", "Pass"}, {" FAIL ", "Fail"}} {
				in, want := c.in, c.want
				got, err := coerce(def, in)
				if err != nil || got != want {
					t.Fatalf("coerce %q: %v %v, want %q", in, got, err, want)
				}
			}
			multi := def
			multi.Kind = "multi_select"
			got, err := coerce(multi, []any{"pass", "fail"})
			if err != nil {
				t.Fatal(err)
			}
			if vals := got.([]string); len(vals) != 2 || vals[0] != "Pass" || vals[1] != "Fail" {
				t.Fatalf("multi select: %v", vals)
			}
		})
	}

	def := repo.FieldDef{Key: "x", Kind: "select", Options: json.RawMessage(`[{"value":"a","label":"Alpha"}]`)}
	if got, err := coerce(def, "alpha"); err != nil || got != "a" {
		t.Fatalf("label match: %v %v", got, err)
	}
	for _, junk := range []string{`{}`, `not json`, `[1, "", {"label":"no value"}]`} {
		def := repo.FieldDef{Key: "x", Kind: "select", Options: json.RawMessage(junk)}
		if vals := optionValues(def); len(vals) != 0 {
			t.Errorf("options %s decoded to %v", junk, vals)
		}
	}
}
