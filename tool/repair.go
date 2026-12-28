package tool

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// InputRules are a tool's own additions to the repairs RepairInput makes. The
// zero value adds none.
type InputRules struct {
	// Renames moves a value sent under an old parameter name to the current
	// one: old path -> new name. A path walks nested objects with "." and the
	// items of an array with "[]" ("outcomes[].evidence" -> "evidence_ids").
	// A value already sent under the new name is kept.
	Renames map[string]string
	// Synonyms are words models send for an enum field that mean one of its
	// values: field name -> word -> declared value. Words compare like enum
	// values do, without case or separators.
	Synonyms map[string]map[string]string
	// Field, when set, sees every declared field once its name and enum value
	// were read, before its type is repaired, and may return another value with
	// a note saying what was read as what. An error refuses the call; its text
	// goes to the model.
	Field func(f InputField) (v any, note string, err error)
}

// InputField is one declared field of a call, as InputRules.Field sees it.
type InputField struct {
	Path   string         // where it is: "filter.top", "items[2].id"
	Name   string         // the declared name
	Schema map[string]any // its schema
	Value  any            // the value sent, as decoded by encoding/json
}

// InputRuler is implemented by a tool with InputRules; the harness applies
// them before it validates a call. Build sets it from Spec.InputRules.
type InputRuler interface{ InputRules() InputRules }

// RepairFor is RepairInput with t's schema and, when t has them, its rules.
func RepairFor(t CoreTool, raw json.RawMessage) (json.RawMessage, []string, error) {
	var rules InputRules
	if r, ok := t.(InputRuler); ok {
		rules = r.InputRules()
	}
	return RepairInput(t.InputSchema(), raw, rules)
}

// RepairInput repairs what a model got nearly right in a call, by the declared
// schema, when there is only one way to read it:
//
//   - a parameter name written another way: camelCase, other separators or
//     case (taskId, task-id for task_id), singular for plural, or one letter
//     off in a name of five letters or more. Only when exactly one declared
//     name matches, it was not sent itself, and the object does not declare
//     itself open to other fields (additionalProperties);
//   - an enum value in another case, with other separators or in the plural;
//   - an empty string where no empty value exists (a number, a boolean, an
//     array, an object, an enum): the field is read as not sent;
//   - one scalar where an array of scalars is declared, as a list of one,
//     unless the text looks like a list or JSON;
//   - the types CoerceInput describes, and the tool's own rules.
//
// It returns the input to use (raw itself when nothing changed), one note per
// repair, sorted, and an error only when rules.Field refuses. It does not
// validate: see ValidateInput.
func RepairInput(schema map[string]any, raw json.RawMessage, rules InputRules) (json.RawMessage, []string, error) {
	if schema == nil || len(raw) == 0 {
		return raw, nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw, nil, nil
	}
	r := &repairer{rules: rules}
	for _, old := range sortedKeys(rules.Renames) {
		r.rename(v, strings.Split(old, "."), rules.Renames[old], "")
	}
	out := r.value(schema, v, "")
	if r.err != nil {
		return raw, nil, r.err
	}
	if len(r.notes) == 0 {
		return raw, nil, nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw, nil, nil
	}
	sort.Strings(r.notes)
	return b, r.notes, nil
}

type repairer struct {
	rules InputRules
	notes []string
	err   error
}

func (r *repairer) note(path, format string, args ...any) {
	r.notes = append(r.notes, at(path)+": "+fmt.Sprintf(format, args...))
}

func (r *repairer) rename(v any, path []string, name, where string) {
	seg, isList := strings.CutSuffix(path[0], "[]")
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	val, sent := m[seg]
	if !sent {
		return
	}
	switch {
	case len(path) == 1:
		if _, taken := m[name]; !taken {
			m[name] = val
			delete(m, seg)
			r.note(join(where, seg), "read as %s (renamed parameter; use %s)", name, name)
		}
	case isList:
		items, _ := val.([]any)
		for i, it := range items {
			r.rename(it, path[1:], name, fmt.Sprintf("%s[%d]", join(where, seg), i))
		}
	default:
		r.rename(val, path[1:], name, join(where, seg))
	}
}

// object repairs the fields of m in name order, so notes and refusals do not
// depend on the map's.
func (r *repairer) object(schema, props, m map[string]any, path string) {
	if extra, set := schema["additionalProperties"]; !set || extra == false {
		// An object open to other fields may mean the key as it was sent.
		r.fieldNames(props, m, path)
	}
	for _, key := range sortedKeys(m) {
		ps, ok := props[key].(map[string]any)
		if !ok {
			continue
		}
		p := join(path, key)
		if noEmptyValue(ps, m[key]) {
			delete(m, key)
			r.note(p, "empty string read as not sent (leave an unused field out)")
			continue
		}
		if s, ok := m[key].(string); ok {
			m[key] = r.enum(ps, key, s, p)
		}
		if r.rules.Field != nil {
			v, note, err := r.rules.Field(InputField{Path: p, Name: key, Schema: ps, Value: m[key]})
			if err != nil {
				r.err = err
				return
			}
			if note != "" {
				m[key] = v
				r.note(p, "%s", note)
			}
		}
		if m[key] = r.value(ps, m[key], p); r.err != nil {
			return
		}
	}
}

// fieldNames moves each undeclared key to the one declared name it spells.
func (r *repairer) fieldNames(props map[string]any, m map[string]any, path string) {
	for _, key := range sortedKeys(m) {
		if _, declared := props[key]; declared {
			continue
		}
		var match []string
		for name := range props {
			if _, sent := m[name]; !sent && sameName(key, name) {
				match = append(match, name)
			}
		}
		if len(match) > 1 {
			// The same letters win over a plural or a typo.
			match = slices.DeleteFunc(match, func(n string) bool { return foldName(n) != foldName(key) })
		}
		if len(match) != 1 {
			continue
		}
		m[match[0]] = m[key]
		delete(m, key)
		r.note(join(path, key), "read as %s, the declared name", match[0])
	}
}

// enum returns the declared value s spells, or s.
func (r *repairer) enum(ps map[string]any, key, s, path string) string {
	values := enumStrings(ps["enum"])
	if len(values) == 0 || slices.Contains(values, s) {
		return s
	}
	var match []string
	for _, v := range values {
		if foldName(v) == foldName(s) {
			match = append(match, v)
		}
	}
	if len(match) == 0 {
		for _, v := range values {
			if n := foldName(v); n != "" && n+"s" == foldName(s) {
				match = append(match, v)
			}
		}
	}
	if len(match) == 0 {
		for word, v := range r.rules.Synonyms[key] {
			if foldName(word) == foldName(s) && !slices.Contains(match, v) {
				match = append(match, v)
			}
		}
	}
	if len(match) != 1 {
		return s
	}
	r.note(path, "%q read as %q, the declared value", s, match[0])
	return match[0]
}

// listOfOne wraps a scalar sent where an array of scalars is declared.
func (r *repairer) listOfOne(items map[string]any, v any, path string) any {
	switch items["type"] {
	case "string", "integer", "number", "boolean":
	default:
		return v
	}
	switch x := v.(type) {
	case float64, bool:
	case string:
		t := strings.TrimSpace(x)
		if t == "" || strings.ContainsAny(t, ",;\n") || strings.ContainsAny(t[:1], "[{") {
			return v
		}
	default:
		return v
	}
	b, _ := json.Marshal(v)
	r.note(path, "single value %s read as a list of one", clip(string(b), 40))
	return []any{v}
}

// noEmptyValue reports whether v is "" for a field that has no empty value.
func noEmptyValue(ps map[string]any, v any) bool {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) != "" {
		return false
	}
	switch ps["type"] {
	case "integer", "number", "boolean", "array", "object":
		return true
	}
	values := enumStrings(ps["enum"])
	return len(values) > 0 && !slices.Contains(values, s)
}

func enumStrings(enum any) []string {
	switch e := enum.(type) {
	case []string:
		return e
	case []any:
		var out []string
		for _, v := range e {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func sameName(sent, declared string) bool {
	a, b := foldName(sent), foldName(declared)
	if a == "" || b == "" {
		return false
	}
	if a == b || a+"s" == b || a == b+"s" {
		return true
	}
	return len(a) >= 5 && len(b) >= 5 && editDistance(a, b, 2) == 1
}

// foldName is a name without case and separators: taskId, task-id and Task ID
// are all task_id.
func foldName(s string) string {
	return strings.NewReplacer("_", "", "-", "", " ", "", ".", "").Replace(strings.ToLower(s))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
