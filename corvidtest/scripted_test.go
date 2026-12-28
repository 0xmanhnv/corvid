package corvidtest

import (
	"context"
	"errors"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
)

// streamTurn drains Stream into an assembled message via the real accumulator,
// the same way the harness does.
func streamTurn(t *testing.T, p *Provider) (llm.Message, string, llm.Usage) {
	t.Helper()
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(context.Background(), llm.CompletionRequest{}) {
		if err != nil {
			t.Fatalf("stream err: %v", err)
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage
}

func TestStreamServesTurnsInOrder(t *testing.T) {
	p := NewProvider(
		ToolTurn("c1", "Bash", `{"command":"echo hi"}`),
		TextTurn("done"),
	)

	msg, stop, _ := streamTurn(t, p)
	if stop != "tool_use" {
		t.Fatalf("turn1 stop=%q", stop)
	}
	uses := msg.ToolUses()
	if len(uses) != 1 || uses[0].ID != "c1" || uses[0].Name != "Bash" || string(uses[0].Input) != `{"command":"echo hi"}` {
		t.Fatalf("turn1 tool_use wrong: %+v", uses)
	}

	msg, stop, _ = streamTurn(t, p)
	if stop != "end_turn" || msg.Text() != "done" {
		t.Fatalf("turn2 = %q / %q", stop, msg.Text())
	}
	if p.Calls() != 2 {
		t.Fatalf("calls=%d", p.Calls())
	}
}

// Complete must assemble the same message Stream does, with usage carried.
func TestCompleteMatchesStream(t *testing.T) {
	mk := func() *Provider {
		return NewProvider(Turn{
			Thinking:  "reasoning",
			Signature: "sig",
			Text:      "answer",
			Usage:     llm.Usage{InputTokens: 11, OutputTokens: 7},
		})
	}
	sMsg, sStop, sUsage := streamTurn(t, mk())
	cMsg, cStop, cUsage, err := mk().Complete(context.Background(), llm.CompletionRequest{})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if sStop != cStop || sStop != "end_turn" {
		t.Fatalf("stop stream=%q complete=%q", sStop, cStop)
	}
	if sMsg.Text() != "answer" || cMsg.Text() != "answer" {
		t.Fatalf("text stream=%q complete=%q", sMsg.Text(), cMsg.Text())
	}
	if sUsage != cUsage || cUsage != (llm.Usage{InputTokens: 11, OutputTokens: 7}) {
		t.Fatalf("usage stream=%+v complete=%+v", sUsage, cUsage)
	}
	if len(sMsg.Content) != len(cMsg.Content) {
		t.Fatalf("block count stream=%d complete=%d", len(sMsg.Content), len(cMsg.Content))
	}
}

func TestRequestsRecorded(t *testing.T) {
	p := NewProvider(TextTurn("a"), TextTurn("b"))
	p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("first")}})
	p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("second")}})
	reqs := p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("recorded %d requests", len(reqs))
	}
	if reqs[0].Messages[0].Text() != "first" || reqs[1].Messages[0].Text() != "second" {
		t.Fatalf("requests not recorded in order: %+v", reqs)
	}
}

func TestFailCallDoesNotConsumeTurn(t *testing.T) {
	boom := errors.New("boom")
	p := NewProvider(TextTurn("only")).FailCall(1, boom)

	// Call 1 fails with the injected error.
	for _, err := range p.Stream(context.Background(), llm.CompletionRequest{}) {
		if !errors.Is(err, boom) {
			t.Fatalf("call 1 err=%v, want boom", err)
		}
		break
	}
	// Call 2 (a retry) still serves the single scripted turn — the fault ate none.
	msg, stop, _ := streamTurn(t, p)
	if stop != "end_turn" || msg.Text() != "only" {
		t.Fatalf("retry = %q / %q", stop, msg.Text())
	}
}

func TestOutOfTurnsErrors(t *testing.T) {
	p := NewProvider(TextTurn("a"))
	streamTurn(t, p) // consume the one turn
	_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{})
	if err == nil {
		t.Fatal("expected an error past the end of the script")
	}
}

func TestAutoToolID(t *testing.T) {
	p := NewProvider(Turn{ToolCalls: []ToolCall{{Name: "X", Input: "{}"}}})
	msg, _, _ := streamTurn(t, p)
	if id := msg.ToolUses()[0].ID; id == "" {
		t.Fatal("empty tool id was not filled")
	}
}
