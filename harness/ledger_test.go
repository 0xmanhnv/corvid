package harness

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// fakeLedger captures the effect records the loop writes.
type fakeLedger struct {
	started  []string // keys
	finished []struct {
		key, text string
	}
}

func (f *fakeLedger) StartEffect(key, _, _ string) { f.started = append(f.started, key) }
func (f *fakeLedger) FinishEffect(key, _, _ string, content []llm.ContentBlock, _ bool, _ llm.Code) {
	text := ""
	if len(content) > 0 {
		text = content[0].Text
	}
	f.finished = append(f.finished, struct{ key, text string }{key, text})
}

func keyedTool(name string) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:   name,
		Schema: map[string]any{"type": "object"},
		Effect: tool.EffectKeyed,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
			return tool.Text("effected"), nil
		},
	})
}

func TestLoopWritesLedgerForKeyedTool(t *testing.T) {
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		toolTurn("c1", "Deploy", `{"env":"prod"}`),
		textTurn("done"),
	}}
	led := &fakeLedger{}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(keyedTool("Deploy")),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Ledger:         led,
	}
	drain(t, in, QueryDeps{CallModel: m.call})

	wantKey := tool.OperationKey("c1", "Deploy", json.RawMessage(`{"env":"prod"}`))
	if len(led.started) != 1 || led.started[0] != wantKey {
		t.Fatalf("started=%v, want one start for %s", led.started, wantKey)
	}
	if len(led.finished) != 1 || led.finished[0].key != wantKey || led.finished[0].text != "effected" {
		t.Fatalf("finished=%+v, want one finish for %s with the result", led.finished, wantKey)
	}
}

func TestLoopDoesNotLedgerRetrySafeTool(t *testing.T) {
	// Read is retry_safe; the undeclared default (Bash) is also silent. Neither
	// should enlist the ledger.
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		toolTurn("c1", "Bash", `{"command":"echo hi"}`),
		textTurn("done"),
	}}
	led := &fakeLedger{}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Ledger:         led,
	}
	drain(t, in, QueryDeps{CallModel: m.call})
	if len(led.started) != 0 || len(led.finished) != 0 {
		t.Fatalf("ledger touched for a non-keyed tool: started=%v finished=%+v", led.started, led.finished)
	}
}
