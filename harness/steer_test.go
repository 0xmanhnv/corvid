package harness

import (
	"context"
	"iter"
	"reflect"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// capturingModel is scriptedModel that also records the messages of each request
// and runs an optional hook at the start of every call (to enqueue steers while
// the loop is running).
type capturingModel struct {
	turns   [][]llm.StreamEvent
	calls   int
	reqMsgs [][]llm.Message
	onCall  func(call int)
}

func (m *capturingModel) call(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.reqMsgs = append(m.reqMsgs, req.Messages)
	if m.onCall != nil {
		m.onCall(m.calls)
	}
	evs := m.turns[m.calls]
	m.calls++
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func textAndToolTurn(text, id, name, input string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SETextDelta, Text: text},
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEToolInputJSON, Text: input},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

func countContains(msgs []llm.Message, s string) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Text(), s) {
			n++
		}
	}
	return n
}

// An immediate steer enqueued mid-run is drained at the next step boundary,
// appended once (deduped by key), and is visible to the next model turn.
func TestSteerDeliveredOnceAtDrainPoint(t *testing.T) {
	m := &capturingModel{turns: [][]llm.StreamEvent{
		toolTurn("c1", "Bash", `{"command":"echo hi"}`),
		textTurn("done"),
	}}
	q := NewSteerQueue()
	m.onCall = func(call int) {
		if call == 0 {
			// Enqueue twice with the same key during the first turn: delivered once.
			q.Enqueue("operator: focus on auth", "k1")
			q.Enqueue("operator: focus on auth", "k1")
		}
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Steer:          q,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonCompleted || term.Text != "done" {
		t.Fatalf("terminal=%+v", term)
	}
	if m.calls != 2 {
		t.Fatalf("expected two turns, calls=%d", m.calls)
	}
	if got := countContains(term.Messages, "operator: focus on auth"); got != 1 {
		t.Fatalf("steer should appear exactly once, got %d", got)
	}
	// The steer rides after the tool_result and is present in the second request.
	if len(m.reqMsgs) < 2 || countContains(m.reqMsgs[1], "operator: focus on auth") != 1 {
		t.Fatalf("steer not visible to the next turn")
	}
}

// StopAfter ends the run cleanly after the current tool step: the step's results
// are recorded, no further turn is taken, and the terminal is ReasonStopAfter
// with no error.
func TestStopAfterEndsCleanlyAfterToolStep(t *testing.T) {
	m := &capturingModel{turns: [][]llm.StreamEvent{
		textAndToolTurn("working", "c1", "Bash", `{"command":"echo hi"}`),
		textTurn("should not reach"),
	}}
	q := NewSteerQueue()
	m.onCall = func(call int) {
		if call == 0 {
			q.StopAfter()
		}
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Steer:          q,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonStopAfter {
		t.Fatalf("reason=%q, want stop_after", term.Reason)
	}
	if term.Err != nil {
		t.Fatalf("stop_after must be a clean stop, got err=%v", term.Err)
	}
	if m.calls != 1 {
		t.Fatalf("expected the run to stop after the first step, calls=%d", m.calls)
	}
	if term.Text != "working" {
		t.Fatalf("partial text=%q, want the first turn's text", term.Text)
	}
	// user, assistant(text+tool_use), user(tool_result): the step's work is kept.
	if len(term.Messages) != 3 {
		t.Fatalf("messages=%d, want the partial conversation kept", len(term.Messages))
	}
}

// StopAfter at a natural stop (the model ended its turn) also ends cleanly and
// suppresses any pending steer.
func TestStopAfterAtNaturalStop(t *testing.T) {
	m := &capturingModel{turns: [][]llm.StreamEvent{
		textTurn("first"),
		textTurn("should not reach"),
	}}
	q := NewSteerQueue()
	q.Enqueue("late steer", "k")
	m.onCall = func(call int) {
		if call == 0 {
			q.StopAfter()
		}
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Steer:          q,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonStopAfter || term.Err != nil {
		t.Fatalf("terminal=%+v", term)
	}
	if m.calls != 1 {
		t.Fatalf("calls=%d, want 1", m.calls)
	}
	if countContains(term.Messages, "late steer") != 0 {
		t.Fatal("a stop request must suppress a pending steer")
	}
}

// A follow-up is held back at a tool-step boundary and delivered only when the
// loop would otherwise stop.
func TestFollowUpDeliveredOnlyAtStop(t *testing.T) {
	m := &capturingModel{turns: [][]llm.StreamEvent{
		toolTurn("c1", "Bash", `{"command":"echo hi"}`),
		textTurn("tentative"),
		textTurn("final"),
	}}
	q := NewSteerQueue()
	q.FollowUp("follow-up: did you check the headers?", "fk")
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Steer:          q,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonCompleted || term.Text != "final" {
		t.Fatalf("terminal=%+v", term)
	}
	if m.calls != 3 {
		t.Fatalf("calls=%d, want 3 (follow-up should add a turn at the stop point)", m.calls)
	}
	if got := countContains(term.Messages, "follow-up: did you check the headers?"); got != 1 {
		t.Fatalf("follow-up should appear once, got %d", got)
	}
	// Not delivered before the second (text) turn — only at the stop point after it.
	if len(m.reqMsgs) >= 2 && countContains(m.reqMsgs[1], "follow-up") != 0 {
		t.Fatal("follow-up leaked into a mid-run step")
	}
}

// With the steering feature unused, the loop and the recorded conversation are
// byte-identical to a run without a SteerQueue at all.
func TestSteerUnusedIsByteIdentical(t *testing.T) {
	script := func() [][]llm.StreamEvent {
		return [][]llm.StreamEvent{
			toolTurn("c1", "Bash", `{"command":"echo hi"}`),
			textTurn("done"),
		}
	}
	run := func(q *SteerQueue) *Terminal {
		m := &scriptedModel{turns: script()}
		in := QueryInput{
			Messages:       []llm.Message{llm.UserText("go")},
			Tools:          tool.NewRegistry(tool.NewBash()),
			PermissionMode: permission.ModeBypass,
			WorkingDir:     "/tmp",
			Steer:          q,
		}
		return drain(t, in, QueryDeps{CallModel: m.call})
	}
	without := run(nil)
	withUnused := run(NewSteerQueue())

	if without.Reason != withUnused.Reason || without.Text != withUnused.Text || without.Turns != withUnused.Turns {
		t.Fatalf("terminals differ: %+v vs %+v", without, withUnused)
	}
	if !reflect.DeepEqual(without.Messages, withUnused.Messages) {
		t.Fatalf("messages differ with an unused SteerQueue:\n%#v\n%#v", without.Messages, withUnused.Messages)
	}
}
