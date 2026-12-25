package subagent

import (
	"context"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// barrierProvider blocks every Stream call until n of them are in flight at
// once, then releases them all. If the subagents ran serially the barrier would
// never fill and the run would hang (caught by the test timeout); its filling
// is the proof of real overlap. peak records the most that were ever in flight.
//
// After release each call waits a per-prompt delay so the replies finish in the
// REVERSE of call order — the ordering assertion then shows results come back in
// call order regardless of which subagent finished first.
type barrierProvider struct {
	n        int
	release  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	inFlight int
	peak     int
}

func newBarrier(n int) *barrierProvider {
	return &barrierProvider{n: n, release: make(chan struct{})}
}

var finishDelay = map[string]time.Duration{"one": 60 * time.Millisecond, "two": 30 * time.Millisecond, "three": 0}

func (b *barrierProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	b.mu.Lock()
	b.inFlight++
	if b.inFlight > b.peak {
		b.peak = b.inFlight
	}
	if b.inFlight >= b.n {
		b.once.Do(func() { close(b.release) })
	}
	b.mu.Unlock()

	select {
	case <-b.release:
	case <-ctx.Done():
	}

	var prompt string
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser && len(m.Content) > 0 {
			prompt = m.Content[len(m.Content)-1].Text
		}
	}
	if d := finishDelay[prompt]; d > 0 {
		time.Sleep(d)
	}
	b.mu.Lock()
	b.inFlight--
	b.mu.Unlock()

	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "reply:" + prompt}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (b *barrierProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range b.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

// threeAgentTurn is a parent model that issues three Agent calls (ids a/b/c) in
// one turn, then ends.
func threeAgentTurn() [][]llm.StreamEvent {
	call := func(id, prompt string) []llm.StreamEvent {
		return []llm.StreamEvent{
			{Type: llm.SEToolUseStart, ToolID: id, ToolName: ToolName},
			{Type: llm.SEToolInputJSON, Text: `{"agent_type":"w","prompt":` + jsonString(prompt) + `}`},
		}
	}
	turn := call("a", "one")
	turn = append(turn, call("b", "two")...)
	turn = append(turn, call("c", "three")...)
	turn = append(turn,
		llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		llm.StreamEvent{Type: llm.SEMessageStop})
	return [][]llm.StreamEvent{turn, textTurn("parent done")}
}

// toolResults returns the tool_result blocks of the (single) tool_result message
// in arrival order: each as {id -> flattened text}.
func toolResults(t *testing.T, msgs []llm.Message) []llm.ContentBlock {
	t.Helper()
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		var res []llm.ContentBlock
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				res = append(res, b)
			}
		}
		if len(res) > 0 {
			return res
		}
	}
	t.Fatal("no tool_result message in conversation")
	return nil
}

func blockText(b llm.ContentBlock) string {
	var s string
	for _, c := range b.Content {
		s += c.Text
	}
	return strings.TrimSpace(s)
}

// Three subagent calls in one turn run concurrently (proved by the barrier), and
// their results come back in call order (a, b, c) even though they finish in the
// reverse order.
func TestSubagentsRunConcurrently(t *testing.T) {
	barrier := newBarrier(3)
	agentTool := NewTool(Config{
		Provider:    barrier,
		ParentTools: tool.NewRegistry(),
		Agents:      map[string]Definition{"w": {Prompt: []string{"worker"}}},
	})
	parent := harness.QueryInput{
		Provider:       &scripted{turns: threeAgentTurn()},
		Messages:       []llm.Message{llm.UserText("start")},
		Tools:          tool.NewRegistry(agentTool),
		WorkingDir:     t.TempDir(),
		PermissionMode: permission.ModeBypass,
	}
	var term *harness.Terminal
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range harness.Query(context.Background(), parent, harness.QueryDeps{}) {
			if err != nil {
				t.Error(err)
			}
			if ev.Kind == harness.KindResult {
				term = ev.Terminal
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out: subagents did not overlap (ran serially), barrier never filled")
	}

	barrier.mu.Lock()
	peak := barrier.peak
	barrier.mu.Unlock()
	if peak < 3 {
		t.Fatalf("peak concurrency = %d, want 3 overlapping subagents", peak)
	}
	if term == nil {
		t.Fatal("no terminal")
	}
	res := toolResults(t, term.Messages)
	wantIDs := []string{"a", "b", "c"}
	wantText := []string{"reply:one", "reply:two", "reply:three"}
	if len(res) != 3 {
		t.Fatalf("got %d tool_result blocks, want 3", len(res))
	}
	for i := range res {
		if res[i].ToolUseID != wantIDs[i] || blockText(res[i]) != wantText[i] {
			t.Fatalf("result %d = (%s %q), want (%s %q) — results out of call order",
				i, res[i].ToolUseID, blockText(res[i]), wantIDs[i], wantText[i])
		}
	}
}

// With cap 1 the three calls never overlap: peak in-flight stays 1. The run
// still completes, proving the cap serializes rather than deadlocks.
func TestSubagentConcurrencyCapSerializes(t *testing.T) {
	var inFlight, peak int32
	prov := funcProvider(func(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond) // hold the slot so an overlap would show
		atomic.AddInt32(&inFlight, -1)
		return func(yield func(llm.StreamEvent, error) bool) {
			yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "ok"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
		}
	})
	agentTool := NewTool(Config{
		Provider:       prov,
		ParentTools:    tool.NewRegistry(),
		Agents:         map[string]Definition{"w": {Prompt: []string{"worker"}}},
		MaxConcurrency: 1,
	})
	parent := harness.QueryInput{
		Provider:       &scripted{turns: threeAgentTurn()},
		Messages:       []llm.Message{llm.UserText("start")},
		Tools:          tool.NewRegistry(agentTool),
		WorkingDir:     t.TempDir(),
		PermissionMode: permission.ModeBypass,
	}
	for _, err := range harness.Query(context.Background(), parent, harness.QueryDeps{}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if peak != 1 {
		t.Fatalf("peak concurrency = %d with cap 1, want 1", peak)
	}
}

// funcProvider adapts a Stream function to llm.Provider.
type funcProvider func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error]

func (f funcProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return f(ctx, req)
}

func (f funcProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range f(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}
