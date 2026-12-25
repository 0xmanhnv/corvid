package harness

import "sync"

// SteerQueue is the host's channel into a running loop: a way to inject an
// operator/host follow-up the loop picks up between steps, or to ask the run to
// stop cleanly after the current step. It is drained at the same safe point as
// background-task notifications (a turn boundary, never mid-tool-result-pairing),
// so a steer is always appended as a whole user message the model sees next turn.
//
// All methods are safe to call concurrently with the running loop; the loop owns
// the conversation and only ever drains through the methods below.
type SteerQueue struct {
	mu      sync.Mutex
	pending []steer
	seen    map[string]bool // dedupe keys already accepted
	stop    bool            // a StopAfter the loop has not yet consumed
}

// steer is one queued message. onStop marks a follow-up: delivered only when the
// loop would otherwise stop, not between tool steps.
type steer struct {
	text   string
	onStop bool
}

// NewSteerQueue returns an empty queue. A session keeps one for its whole life,
// so dedupe keys persist across Prompt calls.
func NewSteerQueue() *SteerQueue { return &SteerQueue{} }

// Enqueue adds an immediate steer: delivered as soon as the loop reaches its next
// drain point (between steps, or when it would otherwise stop). A non-empty key
// deduplicates — the same key enqueued twice is delivered once; an empty key is
// never deduplicated. Returns true when the message was accepted. Empty text is
// dropped.
func (q *SteerQueue) Enqueue(text, dedupeKey string) bool { return q.add(text, dedupeKey, false) }

// FollowUp adds a message delivered only when the loop would otherwise stop (the
// model ended its turn with no tool calls) — a nudge to keep going rather than an
// interruption between steps. Same dedupe rule as Enqueue.
func (q *SteerQueue) FollowUp(text, dedupeKey string) bool { return q.add(text, dedupeKey, true) }

func (q *SteerQueue) add(text, key string, onStop bool) bool {
	if text == "" {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if key != "" {
		if q.seen[key] {
			return false
		}
		if q.seen == nil {
			q.seen = map[string]bool{}
		}
		q.seen[key] = true
	}
	q.pending = append(q.pending, steer{text: text, onStop: onStop})
	return true
}

// StopAfter asks the run to end cleanly after the current model call / tool step
// finishes: the loop stops at its next drain point and returns normally with the
// partial result (ReasonStopAfter), not an error or a context cancel.
func (q *SteerQueue) StopAfter() {
	q.mu.Lock()
	q.stop = true
	q.mu.Unlock()
}

// drain removes and returns the queued steers eligible now, in enqueue order.
// atStop also delivers follow-ups (FollowUp); otherwise they stay pending.
func (q *SteerQueue) drain(atStop bool) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return nil
	}
	var out []string
	keep := q.pending[:0:0]
	for _, s := range q.pending {
		if s.onStop && !atStop {
			keep = append(keep, s)
			continue
		}
		out = append(out, s.text)
	}
	q.pending = keep
	return out
}

// takeStop reports whether a StopAfter is pending and consumes it, so the flag
// never carries into a later run that reuses the queue.
func (q *SteerQueue) takeStop() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	stop := q.stop
	q.stop = false
	return stop
}
