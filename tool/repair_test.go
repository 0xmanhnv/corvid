package tool

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

var repairSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"task_id":   map[string]any{"type": "integer"},
		"page_size": map[string]any{"type": "integer"},
		"query":     map[string]any{"type": "string"},
		"summary":   map[string]any{"type": "string"},
		"state":     map[string]any{"type": "string", "enum": []any{"in_progress", "dead_end"}},
		"tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"steps": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"evidence_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
		}}},
		"open": map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{
			"tags": map[string]any{"type": "string"},
		}},
	},
}

func TestRepairInput(t *testing.T) {
	rules := InputRules{
		Renames:  map[string]string{"q": "query", "steps[].evidence": "evidence_ids"},
		Synonyms: map[string]map[string]string{"state": {"no result": "dead_end"}},
	}
	cases := []struct{ name, in, want string }{
		{"camelCase", `{"taskId":3,"pageSize":20}`, `{"page_size":20,"task_id":3}`},
		{"PascalCase", `{"TaskID":3}`, `{"task_id":3}`},
		{"kebab, space and dot", `{"task-id":3}`, `{"task_id":3}`},
		{"spaces", `{"page size":3}`, `{"page_size":3}`},
		{"camelCase and type", `{"taskId":"3"}`, `{"task_id":3}`},
		{"camelCase in a list", `{"steps":[{"evidenceIds":[1]}]}`, `{"steps":[{"evidence_ids":[1]}]}`},
		{"singular", `{"tag":["a"]}`, `{"tags":["a"]}`},
		{"one letter off", `{"sumary":"x"}`, `{"summary":"x"}`},
		{"enum spelling", `{"state":"Dead-End"}`, `{"state":"dead_end"}`},
		{"enum plural", `{"state":"dead ends"}`, `{"state":"dead_end"}`},
		{"enum synonym", `{"state":"no_result"}`, `{"state":"dead_end"}`},
		{"empty number", `{"task_id":"","query":""}`, `{"query":""}`},
		{"list of one", `{"tags":"a"}`, `{"tags":["a"]}`},
		{"renamed", `{"q":"x"}`, `{"query":"x"}`},
		{"renamed in a list", `{"steps":[{"evidence":"4"}]}`, `{"steps":[{"evidence_ids":[4]}]}`},
	}
	for _, c := range cases {
		got, notes, err := RepairInput(repairSchema, json.RawMessage(c.in), rules)
		if err != nil || string(got) != c.want || len(notes) == 0 {
			t.Errorf("%s: %s (notes %v, err %v), want %s", c.name, got, notes, err, c.want)
		}
		if err := ValidateInput(repairSchema, got); err != nil {
			t.Errorf("%s: repaired input still invalid: %v", c.name, err)
		}
	}
}

// What has two readings, or none, is left as it was sent.
func TestRepairInputLeaves(t *testing.T) {
	for _, in := range []string{
		`{"taskId":1,"task_id":2}`,   // the declared name was sent too
		`{"queue":"x"}`,              // two letters from query
		`{"open":{"tag":"x"}}`,       // an object open to other fields
		`{"state":"finished"}`,       // spells no declared value
		`{"tags":"a, b"}`,            // reads like a list
		`{"tags":"[broken"}`,         // reads like JSON
		`{"q":"x"}`,                  // a rename the tool did not declare
		`{"steps":[{"evidence":1}]}`, // the same inside a list
	} {
		if got, notes := CoerceInput(repairSchema, json.RawMessage(in)); string(got) != in || len(notes) != 0 {
			t.Errorf("%s became %s (%v)", in, got, notes)
		}
	}
	two := map[string]any{"type": "object", "properties": map[string]any{
		"hosta": map[string]any{"type": "string"}, "hostb": map[string]any{"type": "string"},
	}}
	both := map[string]any{"type": "object", "properties": map[string]any{
		"target_id": map[string]any{"type": "integer"}, "target_ids": map[string]any{"type": "array"},
	}}
	if got, _ := CoerceInput(both, json.RawMessage(`{"targetId":5}`)); string(got) != `{"target_id":5}` {
		t.Errorf("the same letters lose to a plural: %s", got)
	}
	if got, _ := CoerceInput(two, json.RawMessage(`{"hostc":"x"}`)); string(got) != `{"hostc":"x"}` {
		t.Errorf("one letter from two names was read as one of them: %s", got)
	}
}

func TestRepairInputField(t *testing.T) {
	rules := InputRules{Field: func(f InputField) (any, string, error) {
		s, ok := f.Value.(string)
		if f.Name != "task_id" || !ok {
			return f.Value, "", nil
		}
		if n, ok := strings.CutPrefix(s, "T"); ok {
			return n, "handle read as an id", nil
		}
		return nil, "", errors.New(f.Path + ": not a task")
	}}
	got, notes, err := RepairInput(repairSchema, json.RawMessage(`{"taskId":"T12"}`), rules)
	if err != nil || string(got) != `{"task_id":12}` || len(notes) != 3 {
		t.Errorf("got %s, %v, %v", got, notes, err)
	}
	if _, _, err := RepairInput(repairSchema, json.RawMessage(`{"task_id":"H3"}`), rules); err == nil || err.Error() != "task_id: not a task" {
		t.Errorf("refusal: %v", err)
	}
}
