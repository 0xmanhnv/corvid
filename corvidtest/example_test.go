package corvidtest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/agentcore"
	"github.com/0xmanhnv/corvid/corvidtest"
	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// echoTool is a hermetic tool: it echoes its "text" argument, touching no
// filesystem or network, so a run driven by it is fully deterministic.
func echoTool() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "echo",
		Description: "Echo the given text back.",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
		},
		ReadOnly:   func(json.RawMessage) bool { return true },
		Concurrent: func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in, &args)
			return tool.Text("echo: " + args.Text), nil
		},
	})
}

// Example drives a whole agentcore run from a fixed script: the model calls a
// tool, sees its result, then answers. No model, no network.
func Example() {
	p := corvidtest.NewProvider(
		corvidtest.ToolTurn("t1", "echo", `{"text":"hello"}`),
		corvidtest.TextTurn("The tool said hello."),
	)
	out, err := agentcore.Run(context.Background(), agentcore.Options{
		Provider:       p,
		SystemPrompt:   []string{"You are a test agent."},
		Tools:          []tool.CoreTool{echoTool()},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     ".",
	}, "use the echo tool")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(out)
	fmt.Println("model calls:", p.Calls())
	// Output:
	// The tool said hello.
	// model calls: 2
}

// TestScriptedDrivesAgentRun checks the end-to-end path through a live Session:
// the tool runs, its result is fed back, and the provider recorded both
// requests — the second carrying the tool_result the loop built.
func TestScriptedDrivesAgentRun(t *testing.T) {
	p := corvidtest.NewProvider(
		corvidtest.ToolTurn("t1", "echo", `{"text":"loop-works"}`),
		corvidtest.TextTurn("done."),
	)
	s := agentcore.NewSession(agentcore.Options{
		Provider:       p,
		SystemPrompt:   []string{"You are a test agent."},
		Tools:          []tool.CoreTool{echoTool()},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	})
	defer s.Close()

	var text string
	for ev, err := range s.Prompt(context.Background(), "run echo") {
		if err != nil {
			t.Fatalf("prompt err: %v", err)
		}
		if ev.Kind == harness.KindText {
			text += ev.Text
		}
	}
	if text != "done." {
		t.Fatalf("streamed text=%q", text)
	}
	if p.Calls() != 2 {
		t.Fatalf("model calls=%d", p.Calls())
	}
	// The conversation: user, user(date reminder), assistant(tool_use), user(tool_result), assistant(text).
	if n := len(s.Messages()); n != 5 {
		t.Fatalf("messages=%d", n)
	}
	// The second request the loop sent must carry the echoed tool result.
	reqs := p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("recorded %d requests", len(reqs))
	}
	if !requestContains(reqs[1], "echo: loop-works") {
		t.Fatalf("second request missing tool result: %+v", reqs[1].Messages)
	}
}

// TestFaultThenResume shows fault injection composing with the script: the
// first run fails at the first model call; a resume run with the same provider
// continues through the untouched script to completion.
func TestFaultThenResume(t *testing.T) {
	boom := errors.New("transient upstream failure")
	p := corvidtest.NewProvider(
		corvidtest.ToolTurn("t1", "echo", `{"text":"resumed"}`),
		corvidtest.TextTurn("finished."),
	).FailCall(1, boom)

	in := harness.QueryInput{
		Provider:       p,
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(echoTool()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}

	// First run: the injected fault ends it as a model error.
	first := drain(t, in)
	if first.Reason != harness.ReasonModelError || !errors.Is(first.Err, boom) {
		t.Fatalf("first run = %s / %v, want model_error / boom", first.Reason, first.Err)
	}

	// Resume: feed the conversation back and run again. Call 1 was the fault and
	// consumed no turn, so the resumed run serves the full two-turn script.
	in.Messages = first.Messages
	second := drain(t, in)
	if second.Reason != harness.ReasonCompleted || second.Text != "finished." {
		t.Fatalf("resume = %s / %q", second.Reason, second.Text)
	}
	if p.Calls() != 3 { // 1 failed + 2 served
		t.Fatalf("model calls=%d", p.Calls())
	}
}

func drain(t *testing.T, in harness.QueryInput) *harness.Terminal {
	t.Helper()
	var term *harness.Terminal
	for ev, err := range harness.Query(context.Background(), in, harness.QueryDeps{}) {
		if err != nil {
			t.Fatalf("event err: %v", err)
		}
		if ev.Kind == harness.KindResult {
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return term
}

func requestContains(req llm.CompletionRequest, s string) bool {
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if strings.Contains(b.Text, s) {
				return true
			}
			for _, inner := range b.Content {
				if strings.Contains(inner.Text, s) {
					return true
				}
			}
		}
	}
	return false
}
