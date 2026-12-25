package hook

import (
	"context"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
)

// PreCompact concatenates the AdditionalContext of its hooks; PostCompact hands
// each hook the before- and after-images.
func TestCompactionHookDispatch(t *testing.T) {
	r := NewRegistry()
	r.On(PreCompact, func(_ context.Context, ev Event) Result {
		if len(ev.Messages) != 1 {
			t.Fatalf("PreCompact saw %d messages, want the pre-image (1)", len(ev.Messages))
		}
		return Result{AdditionalContext: "carry-me"}
	})
	var sawBefore, sawAfter int
	r.On(PostCompact, func(_ context.Context, ev Event) Result {
		sawBefore, sawAfter = len(ev.PriorMessages), len(ev.Messages)
		return Result{}
	})

	before := []llm.Message{llm.UserText("one")}
	after := []llm.Message{llm.UserText("summary"), llm.UserText("two")}
	if got := r.PreCompact(context.Background(), before); got != "carry-me\n" {
		t.Fatalf("PreCompact context = %q, want %q", got, "carry-me\n")
	}
	r.PostCompact(context.Background(), before, after)
	if sawBefore != 1 || sawAfter != 2 {
		t.Fatalf("PostCompact images: before=%d after=%d, want 1 and 2", sawBefore, sawAfter)
	}
}
