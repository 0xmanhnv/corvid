package harness

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// The permission check and the tool see the declared names, whatever spelling
// the model sent.
func TestRepairedInputReachesPermissionAndTool(t *testing.T) {
	var checked, ran string
	probe := tool.Build(tool.Spec{
		Name: "probe",
		Schema: map[string]any{"type": "object", "properties": map[string]any{
			"task_id": map[string]any{"type": "integer"}, "query": map[string]any{"type": "string"},
		}, "required": []any{"task_id"}},
		InputRules: tool.InputRules{Renames: map[string]string{"q": "query"}},
		Permissions: func(_ context.Context, in json.RawMessage, _ permission.Context) permission.Decision {
			checked = string(in)
			return permission.Allowed()
		},
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			ran = string(in)
			if n := len(tool.InputCoercions(ctx)); n != 3 {
				t.Errorf("%d repairs on the context, want 3", n)
			}
			return tool.Text("ok"), nil
		},
	})
	execWith(t, probe, `{"taskId":"7","q":"x"}`)
	const want = `{"query":"x","task_id":7}`
	if checked != want || ran != want {
		t.Errorf("permission saw %s, the tool %s; want %s", checked, ran, want)
	}
}
