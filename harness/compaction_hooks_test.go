package harness

import (
	"context"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// boundaryCompactor compacts on its Nth Pre call (0 = never) by prepending a
// boundary + a summary, like an AutoCompact. Other passes no-op.
type boundaryCompactor struct {
	at    int
	calls int
}

func (c *boundaryCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message {
	c.calls++
	if c.at == 0 || c.calls != c.at {
		return msgs
	}
	out := []llm.Message{
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "auto", MessagesSummarized: len(msgs)}),
		llm.UserText("COMPACTED-SUMMARY"),
	}
	return append(out, msgs...)
}
func (c *boundaryCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}
func (c *boundaryCompactor) IsOverflow(error) bool { return false }

// compactionHookSpy is a HookRunner that also implements CompactionHookRunner.
type compactionHookSpy struct {
	pre, post int
	after     []llm.Message
	inject    string
}

func (h *compactionHookSpy) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return false, "", nil
}
func (h *compactionHookSpy) PostToolUse(context.Context, string, []byte, []byte, bool) {}
func (h *compactionHookSpy) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}
func (h *compactionHookSpy) PreCompact(_ context.Context, _ []llm.Message) string {
	h.pre++
	return h.inject
}
func (h *compactionHookSpy) PostCompact(_ context.Context, _, after []llm.Message) {
	h.post++
	h.after = after
}

func twoTurnToolRun() *scriptedModel {
	return &scriptedModel{turns: [][]llm.StreamEvent{
		toolTurn("c1", "Bash", `{"command":"echo hi"}`),
		textTurn("done"),
	}}
}

// Both compaction hooks fire exactly once on the turn that actually compacts,
// and PreCompact's context is carried into the compacted view.
func TestCompactionHooksFireOnCompaction(t *testing.T) {
	spy := &compactionHookSpy{inject: "operator note: constraints still apply"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Compactor:      &boundaryCompactor{at: 2}, // compact before the 2nd request
		Hooks:          spy,
	}
	if term := drain(t, in, QueryDeps{CallModel: twoTurnToolRun().call}); term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v", term.Reason)
	}
	if spy.pre != 1 {
		t.Fatalf("PreCompact fired %d times, want 1 (one real compaction)", spy.pre)
	}
	if spy.post != 1 {
		t.Fatalf("PostCompact fired %d times, want 1", spy.post)
	}
	found := false
	for _, m := range spy.after {
		for _, b := range m.Content {
			if b.Type == llm.BlockText && strings.Contains(b.Text, "operator note") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("PreCompact AdditionalContext was not carried into the compacted view")
	}
}

// A pass that does not compact fires neither hook.
func TestCompactionHooksSilentWithoutCompaction(t *testing.T) {
	spy := &compactionHookSpy{}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Compactor:      &boundaryCompactor{at: 0}, // never compacts
		Hooks:          spy,
	}
	if term := drain(t, in, QueryDeps{CallModel: twoTurnToolRun().call}); term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v", term.Reason)
	}
	if spy.pre != 0 || spy.post != 0 {
		t.Fatalf("hooks fired without a compaction: pre=%d post=%d", spy.pre, spy.post)
	}
}
