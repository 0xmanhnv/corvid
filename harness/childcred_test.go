package harness

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// QueryInput.ChildCredential reaches every tool call of the run as
// ToolContext.ChildCredential; without it the field stays nil.
func TestChildCredentialReachesTools(t *testing.T) {
	for _, want := range []*tool.Credential{nil, {UID: 20001, GID: 20001, Groups: []uint32{10002}}} {
		var got *tool.Credential
		probe := tool.Build(tool.Spec{
			Name: "Probe", Description: "probe", Schema: map[string]any{"type": "object"},
			Run: func(_ context.Context, _ json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
				got = tc.ChildCredential
				return tool.Text("ok"), nil
			},
		})
		in := QueryInput{Tools: tool.NewRegistry(probe), PermissionMode: permission.ModeBypass, ChildCredential: want}
		runOneCall(t, in, "Probe", `{}`)
		if got != want {
			t.Fatalf("ToolContext.ChildCredential = %+v, want %+v", got, want)
		}
	}
}
