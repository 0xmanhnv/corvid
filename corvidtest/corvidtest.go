// Package corvidtest provides deterministic, offline test doubles for driving a
// corvid agent without a live model or network, so a host embedding corvid can
// test its agent the way corvid tests itself.
//
// The headline is Provider: a scripted llm.Provider built from a list of Turns.
// It serves one Turn per model call, in order, over both the streaming
// (Provider.Stream) and non-streaming (Provider.Complete) paths, and records
// every request it saw so a test can assert on what the loop sent. It plugs in
// wherever a real provider does — agentcore.Options.Provider,
// harness.QueryInput.Provider — so a whole agent run can be driven end to end
// from a fixed script.
//
// FailCall adds fault injection on top: the n-th model call returns an error
// instead of a turn, for exercising a host's retry or resume path. The failing
// call consumes no turn, so a run that re-asks serves the turn it would have.
//
// The package is stdlib-only and depends on nothing but llm.
//
// Record/replay of real-provider HTTP is intentionally not here. The llm tests
// drive hand-written SSE through httptest per case rather than through a
// reusable recorder, so there is no shape to lift; scripted turns plus faults
// cover the deterministic-offline need. (TODO: add an httprr-style record/replay
// helper if the llm adapters grow a reusable cassette shape.)
package corvidtest

import (
	"context"
	"fmt"
	"iter"
	"sync"

	"github.com/0xmanhnv/corvid/llm"
)

// ToolCall is one tool invocation a scripted Turn tells the model to make. An
// empty ID is filled with a deterministic one ("call_<n>") when the turn is
// served, so the loop has something to pair the tool_result to.
type ToolCall struct {
	ID    string
	Name  string
	Input string // raw JSON arguments; invalid JSON is replayed as-is (the loop coerces it to {})
}

// Turn is one scripted model response. A Provider serves one per model call, in
// order. Content is emitted thinking → text → tool calls, then a stop. The zero
// Turn is a bare end_turn with no content.
type Turn struct {
	Thinking   string     // a thinking block, before the text
	Signature  string     // the thinking block's replay signature (optional)
	Text       string     // an assistant text block
	ToolCalls  []ToolCall // tool_use blocks, after the text
	StopReason string     // "" means "tool_use" when the turn has calls, else "end_turn"
	Usage      llm.Usage  // token usage reported for the turn
}

// TextTurn is a turn that only says text and ends (stop_reason end_turn).
func TextTurn(text string) Turn { return Turn{Text: text} }

// ToolTurn is a turn that makes one tool call and stops for its result
// (stop_reason tool_use).
func ToolTurn(id, name, inputJSON string) Turn {
	return Turn{ToolCalls: []ToolCall{{ID: id, Name: name, Input: inputJSON}}}
}

// stopReason resolves the wire stop reason: the explicit one, else tool_use
// when the turn makes calls, else end_turn.
func (t Turn) stopReason() string {
	if t.StopReason != "" {
		return t.StopReason
	}
	if len(t.ToolCalls) > 0 {
		return "tool_use"
	}
	return "end_turn"
}

// events renders the turn as the normalized stream the adapters would emit.
func (t Turn) events() []llm.StreamEvent {
	var evs []llm.StreamEvent
	if t.Thinking != "" || t.Signature != "" {
		evs = append(evs, llm.StreamEvent{Type: llm.SEThinkingDelta, Text: t.Thinking})
		if t.Signature != "" {
			evs = append(evs, llm.StreamEvent{Type: llm.SEThinkingSignature, Text: t.Signature})
		}
	}
	if t.Text != "" {
		evs = append(evs, llm.StreamEvent{Type: llm.SETextDelta, Text: t.Text})
	}
	for _, c := range t.ToolCalls {
		evs = append(evs, llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: c.ID, ToolName: c.Name})
		if c.Input != "" {
			evs = append(evs, llm.StreamEvent{Type: llm.SEToolInputJSON, Text: c.Input})
		}
	}
	// Usage rides the stop delta, the same event the real adapters carry it on.
	evs = append(evs, llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: t.stopReason(), Usage: t.Usage})
	evs = append(evs, llm.StreamEvent{Type: llm.SEMessageStop})
	return evs
}

// Provider is a scripted llm.Provider. It serves its Turns in order, one per
// model call, and records every request. It is safe for concurrent use so a run
// that fans out to subagents sharing it stays race-free.
type Provider struct {
	mu       sync.Mutex
	turns    []Turn
	faults   map[int]error
	next     int                     // index of the next turn to serve
	calls    int                     // lifetime model-call count (Stream + Complete)
	requests []llm.CompletionRequest // every request seen, in order, failures included
}

// NewProvider builds a scripted provider that serves the given turns in order.
func NewProvider(turns ...Turn) *Provider {
	return &Provider{turns: turns}
}

// FailCall makes the n-th model call (1-based, counting every Stream and
// Complete) return err instead of a turn. A failing call consumes no turn, so a
// later run that re-asks — a retry or a resume — serves the turn it would have.
// Chainable.
func (p *Provider) FailCall(n int, err error) *Provider {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.faults == nil {
		p.faults = map[int]error{}
	}
	p.faults[n] = err
	return p
}

// Requests returns a copy of every CompletionRequest the provider was asked to
// serve, in order, including the ones that failed.
func (p *Provider) Requests() []llm.CompletionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.CompletionRequest(nil), p.requests...)
}

// Calls returns the number of model calls made so far.
func (p *Provider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// serve records the request, advances the call counter, and returns either the
// events for the next turn or an error (an injected fault, or running past the
// end of the script).
func (p *Provider) serve(req llm.CompletionRequest) ([]llm.StreamEvent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.requests = append(p.requests, req)
	if err := p.faults[p.calls]; err != nil {
		return nil, err
	}
	if p.next >= len(p.turns) {
		return nil, fmt.Errorf("corvidtest: no scripted turn for model call %d (script has %d turns)", p.calls, len(p.turns))
	}
	t := p.turns[p.next]
	p.next++
	fillIDs(&t, p.calls)
	return t.events(), nil
}

// fillIDs gives every tool call a stable id when the script left it empty.
func fillIDs(t *Turn, call int) {
	if len(t.ToolCalls) == 0 {
		return
	}
	calls := append([]ToolCall(nil), t.ToolCalls...)
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("call_%d_%d", call, i)
		}
	}
	t.ToolCalls = calls
}

// Stream serves the next scripted turn as a normalized event stream. A fault is
// delivered as a terminal (zero, err), ending iteration like a dropped
// connection.
func (p *Provider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	evs, err := p.serve(req)
	return func(yield func(llm.StreamEvent, error) bool) {
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// Complete serves the next scripted turn as a single assembled message, the
// non-streaming counterpart of Stream. The message is built from the same
// events through llm's own accumulator, so the two paths agree byte for byte.
func (p *Provider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	evs, err := p.serve(req)
	if err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	acc := llm.NewAccumulator()
	for _, ev := range evs {
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}
