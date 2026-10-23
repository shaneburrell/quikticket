package tickets

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/shaneburrell/quikticket/internal/repo"
)

// Custom fields are how an admin adapts quikticket to their process without a schema
// change. Values live in tickets.custom_fields (jsonb); the definitions below decide
// what is allowed, so the database stays honest even if a client is creative.

// normalizeCustom validates an incoming custom-field map against the type's field
// definitions. When onCreate is true, required_on_create fields must be present; on
// update they are not re-checked (a ticket created before a field existed must stay
// editable). Unknown keys are rejected only once the tenant has defined fields, so a
// tenant that never configured any can still stash free-form metadata.
func normalizeCustom(fields []repo.FieldDef, in map[string]any, onCreate bool) (map[string]any, error) {
	if len(in) > MaxCustomFields {
		return nil, fmt.Errorf("%w: at most %d custom fields", ErrInvalid, MaxCustomFields)
	}
	defined := make(map[string]repo.FieldDef, len(fields))
	for _, f := range fields {
		defined[f.Key] = f
	}

	out := make(map[string]any, len(in))
	for k, v := range in {
		key := strings.TrimSpace(k)
		if key == "" {
			return nil, fmt.Errorf("%w: custom field names must not be blank", ErrInvalid)
		}
		def, ok := defined[key]
		if !ok {
			if len(fields) > 0 {
				return nil, fmt.Errorf("%w: unknown custom field %q (defined: %s)",
					ErrInvalid, key, strings.Join(fieldKeys(fields), ", "))
			}
			if customValueTooBig(v) {
				return nil, fmt.Errorf("%w: custom field %s exceeds %d bytes", ErrInvalid, key, MaxCustomValueBytes)
			}
			out[key] = v
			continue
		}
		if v == nil {
			if def.RequiredOnCreate && onCreate {
				return nil, fmt.Errorf("%w: %s (%s) is required", ErrInvalid, def.Label, def.Key)
			}
			continue
		}
		coerced, err := coerce(def, v)
		if err != nil {
			return nil, err
		}
		if customValueTooBig(coerced) {
			return nil, fmt.Errorf("%w: custom field %s exceeds %d bytes", ErrInvalid, key, MaxCustomValueBytes)
		}
		out[key] = coerced
	}

	if onCreate {
		for _, def := range fields {
			if !def.RequiredOnCreate {
				continue
			}
			if _, ok := out[def.Key]; ok {
				continue
			}
			if def.DefaultValue != "" {
				coerced, err := coerce(def, def.DefaultValue)
				if err == nil {
					out[def.Key] = coerced
					continue
				}
			}
			return nil, fmt.Errorf("%w: %s (%s) is required", ErrInvalid, def.Label, def.Key)
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("%w: custom fields are not valid JSON", ErrInvalid)
	}
	if len(raw) > MaxCustomBytes {
		return nil, fmt.Errorf("%w: custom fields exceed %d bytes", ErrInvalid, MaxCustomBytes)
	}
	return out, nil
}

func customValueTooBig(v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return true
	}
	return len(b) > MaxCustomValueBytes
}

// mergeTicketCustom overlays patch onto the stored custom_fields document and
// validates the result the same way Update does. onCreate stays false, so a
// transition that sends only a resolution code does not re-demand fields that
// were required only at create, and keys the patch omits are kept.
func mergeTicketCustom(fields []repo.FieldDef, existing json.RawMessage, patch map[string]any, required []string) ([]byte, error) {
	cur := map[string]any{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &cur); err != nil {
			cur = map[string]any{}
		}
	}
	// A workflow edge can require custom.resolution_code on a type whose field
	// catalog does not define it (service requests). Those keys are stored as
	// strings. Every other unknown key is still rejected by normalizeCustom.
	allowed := map[string]bool{}
	for _, name := range required {
		if strings.HasPrefix(name, "custom.") {
			allowed[strings.TrimPrefix(name, "custom.")] = true
		}
	}
	defined := map[string]bool{}
	for _, f := range fields {
		defined[f.Key] = true
	}
	strict := map[string]any{}
	extras := map[string]any{}
	for k, v := range patch {
		if len(fields) > 0 && !defined[k] && allowed[k] {
			extras[k] = v
			continue
		}
		strict[k] = v
	}
	merged, err := normalizeCustom(fields, mergeCustom(cur, strict), false)
	if err != nil {
		return nil, err
	}
	for k, v := range extras {
		if v == nil {
			delete(merged, k)
			continue
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("%w: custom.%s must be a non-empty string", ErrInvalid, k)
		}
		merged[k] = s
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("tickets: custom fields: %w", err)
	}
	return b, nil
}

// mergeCustom applies a patch over an existing value map. A nil value deletes the key,
// which is how a client clears an optional field.
func mergeCustom(existing, patch map[string]any) map[string]any {
	out := make(map[string]any, len(existing)+len(patch))
	for k, v := range existing {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func fieldKeys(fields []repo.FieldDef) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Key)
	}
	return out
}

// coerce checks one value against its field definition and returns the canonical form
// that will be stored in jsonb.
func coerce(def repo.FieldDef, v any) (any, error) {
	switch def.Kind {
	case "text", "textarea", "user", "email":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: %s expects a string", ErrInvalid, def.Key)
		}
		if def.Kind == "email" && s != "" && !emailLike.MatchString(s) {
			return nil, fmt.Errorf("%w: %s expects an email address", ErrInvalid, def.Key)
		}
		return strings.TrimSpace(s), nil

	case "number":
		switch n := v.(type) {
		case float64:
			return n, nil
		case int:
			return float64(n), nil
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil {
				return nil, fmt.Errorf("%w: %s expects a number", ErrInvalid, def.Key)
			}
			return f, nil
		}
		return nil, fmt.Errorf("%w: %s expects a number", ErrInvalid, def.Key)

	case "bool":
		switch b := v.(type) {
		case bool:
			return b, nil
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(b))
			if err != nil {
				return nil, fmt.Errorf("%w: %s expects true or false", ErrInvalid, def.Key)
			}
			return parsed, nil
		}
		return nil, fmt.Errorf("%w: %s expects true or false", ErrInvalid, def.Key)

	case "date":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: %s expects a date (YYYY-MM-DD or RFC3339)", ErrInvalid, def.Key)
		}
		t, err := ParseTime(s)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, def.Key, err)
		}
		return t.Format("2006-01-02"), nil

	case "select":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: %s expects one of the listed options", ErrInvalid, def.Key)
		}
		opt, ok := optionValue(def, s)
		if !ok {
			return nil, fmt.Errorf("%w: %s must be one of [%s]", ErrInvalid, def.Key, strings.Join(optionValues(def), ", "))
		}
		return opt, nil

	case "multi_select":
		raw, ok := v.([]any)
		if !ok {
			if arr, ok := v.([]string); ok {
				raw = make([]any, len(arr))
				for i, s := range arr {
					raw[i] = s
				}
			} else {
				return nil, fmt.Errorf("%w: %s expects a list", ErrInvalid, def.Key)
			}
		}
		out := make([]string, 0, len(raw))
		for _, e := range raw {
			s, _ := e.(string)
			opt, ok := optionValue(def, s)
			if !ok {
				return nil, fmt.Errorf("%w: %s contains %q, which is not an option", ErrInvalid, def.Key, s)
			}
			out = append(out, opt)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %s has an unknown kind %q", ErrInvalid, def.Key, def.Kind)
}

// option is one entry of a select/multi_select definition: [{"value":"na","label":"North America"}].
type option struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// options decodes a field's option list. Each entry may be the canonical object
// or a bare string, which early workflow-editor rows stored (["Pass","Fail"]).
func options(def repo.FieldDef) []option {
	if len(def.Options) == 0 {
		return nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(def.Options, &raw); err != nil {
		return nil
	}
	out := make([]option, 0, len(raw))
	for _, entry := range raw {
		var o option
		if err := json.Unmarshal(entry, &o); err != nil {
			var s string
			if json.Unmarshal(entry, &s) != nil {
				continue
			}
			o = option{Value: s}
		}
		if strings.TrimSpace(o.Value) == "" {
			continue
		}
		out = append(out, o)
	}
	return out
}

// optionValue matches case-insensitively and also accepts the human label, because
// agents quote what a human reads in the UI rather than the stored value.
func optionValue(def repo.FieldDef, want string) (string, bool) {
	want = strings.TrimSpace(want)
	for _, o := range options(def) {
		if strings.EqualFold(o.Value, want) {
			return o.Value, true
		}
	}
	for _, o := range options(def) {
		if strings.EqualFold(o.Label, want) {
			return o.Value, true
		}
	}
	return "", false
}

func optionValues(def repo.FieldDef) []string {
	opts := options(def)
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		out = append(out, o.Value)
	}
	return out
}

var emailLike = regexp.MustCompile(`^[^@\s]+@[^@\s.]+\.[^@\s]+$`)
