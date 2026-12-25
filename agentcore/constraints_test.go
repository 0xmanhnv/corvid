package agentcore

import (
	"context"
	"iter"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// boundaryCompactor compacts on its Nth Pre call by prepending a boundary + a
// summary message, mimicking an AutoCompact. Earlier passes no-op. It lets a
// test put a real compaction between two model requests, deterministically.
type boundaryCompactor struct {
	at        int
	calls     int
	compacted bool
}

func (c *boundaryCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message {
	c.calls++
	if c.calls != c.at {
		return msgs
	}
	c.compacted = true
	out := []llm.Message{
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "auto", MessagesSummarized: len(msgs)}),
		llm.UserText("COMPACTED-SUMMARY: earlier work condensed."),
	}
	return append(out, msgs...)
}

func (c *boundaryCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}
func (c *boundaryCompactor) IsOverflow(error) bool { return false }

// Operator constraints ride in the system prefix of every request, before and
// after a compaction, and never enter the message history — the one place
// compaction edits. So a compaction can neither summarize nor drop them.
func TestConstraintsRideSystemPrefixAcrossCompaction(t *testing.T) {
	const rule = "NEVER delete the production database"
	var reqs []llm.CompletionRequest
	call := 0
	model := func(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		reqs = append(reqs, req)
		turn := call
		call++
		return func(yield func(llm.StreamEvent, error) bool) {
			var evs []llm.StreamEvent
			if turn == 0 { // a tool turn forces a second request within one prompt
				evs = []llm.StreamEvent{
					{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "Bash"},
					{Type: llm.SEToolInputJSON, Text: `{"command":"echo hi"}`},
					{Type: llm.SEMessageDelta, StopReason: "tool_use"},
					{Type: llm.SEMessageStop},
				}
			} else {
				evs = []llm.StreamEvent{
					{Type: llm.SETextDelta, Text: "done"},
					{Type: llm.SEMessageDelta, StopReason: "end_turn"},
					{Type: llm.SEMessageStop},
				}
			}
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
	fc := &boundaryCompactor{at: 2} // compact just before the second request
	s := NewSession(Options{
		SystemPrompt:   []string{"base system prompt"},
		Constraints:    []string{rule},
		Compactor:      fc,
		Tools:          []tool.CoreTool{tool.NewBash()},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Deps:           harness.QueryDeps{CallModel: model},
	})
	defer s.Close()
	drainPrompt(t, s, "go")

	if len(reqs) < 2 {
		t.Fatalf("want >=2 requests (one before, one after compaction), got %d", len(reqs))
	}
	if !fc.compacted {
		t.Fatal("the fake compactor never compacted; the test would prove nothing")
	}
	// The request after the compaction really does send the compacted view.
	if !messagesContain(reqs[1].Messages, "COMPACTED-SUMMARY") {
		t.Fatal("request after compaction does not carry the summary; compaction did not take effect")
	}
	for i, r := range reqs {
		sys := strings.Join(r.System, "\n")
		if !strings.Contains(sys, rule) {
			t.Fatalf("request %d: operator constraint missing from the system prompt", i)
		}
		if !strings.Contains(sys, "<operator-constraints>") {
			t.Fatalf("request %d: constraints block is not labelled", i)
		}
		// The rule must never land in the message history: that is what a
		// compaction rewrites, and it must not be able to touch the rule.
		if messagesContain(r.Messages, rule) {
			t.Fatalf("request %d: constraint leaked into the message history (compaction could then drop it)", i)
		}
	}
}

func messagesContain(msgs []llm.Message, s string) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			if strings.Contains(b.Text, s) {
				return true
			}
		}
	}
	return false
}

// With no Constraints the system prompt is byte-for-byte what it was before the
// feature: same segments, same boundary, no label added.
func TestNoConstraintsLeavesSystemUnchanged(t *testing.T) {
	cases := []struct {
		name     string
		system   []string
		appendS  []string
		boundary int
	}{
		{"plain", []string{"a", "b"}, nil, 0},
		{"with append and host boundary", []string{"a", "b"}, []string{"c"}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := NewSession(Options{SystemPrompt: c.system, AppendSystemPrompt: c.appendS, DynamicBoundary: c.boundary})
			defer base.Close()
			withNil := NewSession(Options{SystemPrompt: c.system, AppendSystemPrompt: c.appendS, DynamicBoundary: c.boundary, Constraints: nil})
			defer withNil.Close()
			withBlank := NewSession(Options{SystemPrompt: c.system, AppendSystemPrompt: c.appendS, DynamicBoundary: c.boundary, Constraints: []string{"", "  "}})
			defer withBlank.Close()

			wantSeg, wantB := base.system()
			for _, s := range []*Session{withNil, withBlank} {
				gotSeg, gotB := s.system()
				if gotB != wantB {
					t.Fatalf("boundary = %d, want %d (unchanged)", gotB, wantB)
				}
				if strings.Join(gotSeg, "\x00") != strings.Join(wantSeg, "\x00") {
					t.Fatalf("segments = %q, want %q (unchanged)", gotSeg, wantSeg)
				}
				if strings.Contains(strings.Join(gotSeg, "\n"), "operator-constraints") {
					t.Fatal("a constraints block was rendered for no/blank constraints")
				}
			}
		})
	}
}

// Constraints land in the static (cached) prefix: prepended, and a host boundary
// shifts right by one so the block stays ahead of it.
func TestConstraintsPlacedInStaticPrefix(t *testing.T) {
	cases := []struct {
		name     string
		boundary int // host DynamicBoundary
		wantB    int // resolved boundary
	}{
		{"no host boundary: whole prompt static", 0, 0},
		{"host boundary shifts right by one", 1, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(Options{SystemPrompt: []string{"a", "b"}, DynamicBoundary: c.boundary, Constraints: []string{"rule one"}})
			defer s.Close()
			seg, b := s.system()
			if !strings.HasPrefix(seg[0], "<operator-constraints>") {
				t.Fatalf("constraints are not the first segment: %q", seg)
			}
			if b != c.wantB {
				t.Fatalf("boundary = %d, want %d", b, c.wantB)
			}
			// The block sits at index 0; a boundary of 0 caches the whole prompt,
			// any positive boundary is > 0 so index 0 is below it. Either way the
			// constraints are in the static (cached) prefix.
		})
	}
}

func TestRenderConstraints(t *testing.T) {
	if got := renderConstraints(nil); got != "" {
		t.Fatalf("nil = %q, want empty", got)
	}
	if got := renderConstraints([]string{"", "   ", "\n"}); got != "" {
		t.Fatalf("all-blank = %q, want empty", got)
	}
	got := renderConstraints([]string{"  keep secrets  ", "", "no deletes"})
	if !strings.HasPrefix(got, "<operator-constraints>\n") || !strings.HasSuffix(got, "\n</operator-constraints>") {
		t.Fatalf("block not wrapped: %q", got)
	}
	if !strings.Contains(got, "\n- keep secrets\n") { // trimmed, bulleted
		t.Fatalf("first rule not a trimmed bullet: %q", got)
	}
	if !strings.Contains(got, "\n- no deletes\n</operator-constraints>") {
		t.Fatalf("second rule missing: %q", got)
	}
	if strings.Contains(got, "- \n") {
		t.Fatalf("a blank rule became a bullet: %q", got)
	}
}
