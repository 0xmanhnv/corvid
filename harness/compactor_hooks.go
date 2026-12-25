package harness

import (
	"context"

	"github.com/0xmanhnv/corvid/llm"
)

// CompactionHookRunner is optionally implemented by a HookRunner that wants to
// observe compaction. The loop fires the two only on a pass that actually
// condensed history (a new summary boundary), never on the many passes that
// no-op: PreCompact is shown the conversation as it stood and may return
// context to carry forward into the compacted view; PostCompact is shown the
// before- and after-images. A HookRunner without these methods sees no change.
type CompactionHookRunner interface {
	PreCompact(ctx context.Context, msgs []llm.Message) (additionalContext string)
	PostCompact(ctx context.Context, before, after []llm.Message)
}

// fireCompactionHooks fires the compaction hooks when the pass that produced
// after actually compacted (a boundary beyond the ones already recorded). It
// returns after, with any PreCompact context appended so it rides into the next
// request. before is the history as it stood before the pass. With no
// CompactionHookRunner, or no new boundary, after is returned unchanged.
func (l *loop) fireCompactionHooks(before, after []llm.Message) []llm.Message {
	if countBoundaries(after) <= l.boundaryCount {
		return after // the pass did not compact
	}
	ch, ok := l.in.Hooks.(CompactionHookRunner)
	if !ok {
		return after
	}
	if add := ch.PreCompact(l.ctx, before); add != "" {
		m := llm.UserText(add)
		after = append(after, m)
		l.record(m, llm.Usage{})
	}
	ch.PostCompact(l.ctx, before, after)
	return after
}

// RequestPrefixAware is optionally implemented by a Compactor that makes model
// calls of its own (a summary) and wants them to share the run's prompt cache.
// The loop calls SetRequestPrefix when a run starts, with the request it is
// going to send minus the conversation: the system prompt and boundary, the
// tool list and the session settings. It calls it again if the tool list
// changes (a wrap-up that hides tools, Settlement.HideDisabledTools). The loop
// puts nothing in front of the conversation, so Messages is empty. A call
// built on that prefix and followed by the conversation reads the cache the
// run's own requests wrote, instead of paying for the whole history as fresh
// input.
type RequestPrefixAware interface {
	SetRequestPrefix(prefix llm.CompletionRequest)
}

// CompactionUsageReporter is optionally implemented by a Compactor whose work
// costs tokens. The loop calls TakeUsage after each Pre and Reactive and adds
// the result to the run's usage, so a summary is accounted for like any other
// model call. TakeUsage returns the usage since it was last called.
type CompactionUsageReporter interface {
	TakeUsage() llm.Usage
}

// CompactionRecorder is optionally implemented by a Recorder that can persist
// what a compaction leaves behind — the boundary and the messages after it —
// as one unit. The loop then calls RecordCompaction once instead of
// RecordBoundary followed by one RecordMessage per message, so a crash cannot
// leave a boundary on disk with only part of the tail it hides the history
// behind. msgs starts with the boundary marker.
type CompactionRecorder interface {
	RecordCompaction(meta llm.BoundaryMeta, msgs []llm.Message)
}

// announcePrefix hands the run's request prefix to a Compactor that asked for
// it. schemas is the tool list the run sends.
func (l *loop) announcePrefix(schemas []llm.ToolSchema) {
	pa, ok := l.in.Compactor.(RequestPrefixAware)
	if !ok {
		return
	}
	prefix := llm.CompletionRequest{
		System:          l.in.System,
		DynamicBoundary: l.in.DynamicBoundary,
		Tools:           schemas,
		Temperature:     l.in.Temperature,
	}
	l.in.ModelSettings.Apply(&prefix)
	pa.SetRequestPrefix(prefix)
}

// absorbCompactionUsage adds what the Compactor spent since the last call to
// the run's usage.
func (l *loop) absorbCompactionUsage() {
	if r, ok := l.in.Compactor.(CompactionUsageReporter); ok {
		l.usage.Add(r.TakeUsage())
	}
}
