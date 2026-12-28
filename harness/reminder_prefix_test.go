package harness

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/tool"
)

// cachedPrefix is what a request asks the provider to cache of the
// conversation: the rendered request up to the end of the last block that
// carries a cache marker. The next request reads that entry only if it starts
// with exactly these bytes.
func (r wireRequest) cachedPrefix(t *testing.T) []byte {
	t.Helper()
	const marker = `,"cache_control":{`
	i := bytes.LastIndex(r.Messages, []byte(marker))
	if i < 0 {
		t.Fatalf("request marks no conversation breakpoint: %s", tailOf(r.Messages))
	}
	var out []byte
	out = append(out, unmarked(r.Tools)...)
	out = append(out, unmarked(r.System)...)
	return append(out, unmarked(r.Messages[:i])...)
}

const (
	dayOne = "<system-reminder>\n# date\nday one\n</system-reminder>"
	dayTwo = "<system-reminder>\n# date\nday two, with more to say\n</system-reminder>"
)

// A reminder is said once and stays where it was said, and a changed one is
// added after what is there. So each request starts with the whole one before it,
// across tool steps and across two prompts with different reminders: the cache
// reads all of it back, and thinking replayed from an earlier step still follows
// the messages it was written after (newer Claude models check that).
func TestRequestsOnlyGrow(t *testing.T) {
	const turns = 4
	f := newFakeAnthropic(t, "Lookup", turns)
	in := QueryInput{Provider: f.provider(t), Tools: tool.NewRegistry(bulkTool("Lookup", 500)), SystemReminder: dayOne}
	first := runLoop(t, in)

	f.mu.Lock()
	f.turns += turns // the second prompt gets tool turns too (one fewer: the first prompt's answer counted)
	f.mu.Unlock()
	in.Messages = append(append([]llm.Message{}, first.Messages...), llm.UserText("and the rest"))
	in.SystemReminder = dayTwo
	runLoop(t, in)

	reqs := f.requests()
	if len(reqs) != 2*turns+1 {
		t.Fatalf("%d requests, want %d", len(reqs), 2*turns+1)
	}
	for i, r := range reqs {
		two := 0
		if i > turns {
			two = 1
		}
		if a, b := bytes.Count(r.Messages, []byte("day one")), bytes.Count(r.Messages, []byte("day two")); a != 1 || b != two {
			t.Fatalf("request %d carries the reminders %d and %d times: %s", i, a, b, tailOf(r.Messages))
		}
		if i == 0 {
			continue
		}
		if prev := reqs[i-1].cachedPrefix(t); !bytes.HasPrefix(r.rendered(), prev) {
			t.Fatalf("request %d does not start with what request %d cached", i, i-1)
		}
		// Not only what was cached: all of it, but for the brackets that close it.
		prev := bytes.TrimRight(unmarked(reqs[i-1].Messages), "]}")
		if !bytes.HasPrefix(unmarked(r.Messages), prev) {
			t.Fatalf("request %d changes what request %d sent:\nbefore: %s\nnow:    %s", i, i-1, tailOf(prev), tailOf(unmarked(r.Messages)))
		}
	}
}

// The latest reminder is what counts: going back to an earlier text says it
// again, and saying the same one twice adds nothing.
func TestReminderIsSaidWhenTheLatestDiffers(t *testing.T) {
	var msgs []llm.Message
	said := func(reminder string) int {
		m := &scriptedModel{turns: [][]llm.StreamEvent{textTurn("ok")}}
		term := drain(t, QueryInput{Messages: append(msgs, llm.UserText("hi")), SystemReminder: reminder}, QueryDeps{CallModel: m.call})
		msgs = term.Messages
		n := 0
		for _, m := range msgs {
			for _, b := range m.Content {
				if strings.HasPrefix(b.Text, "<system-reminder>") {
					n++
				}
			}
		}
		return n
	}
	for i, c := range []struct {
		text string
		want int
	}{{dayOne, 1}, {dayOne, 1}, {dayTwo, 2}, {dayOne, 3}, {dayOne, 3}} {
		if got := said(c.text); got != c.want {
			t.Fatalf("prompt %d: %d reminders in the history, want %d", i, got, c.want)
		}
	}
}

// The working frame changes at every call, so it stays after the cache
// breakpoint: a new one costs nothing but itself.
func TestWorkingFrameDoesNotBreakTheCachedPrefix(t *testing.T) {
	f := newFakeAnthropic(t, "Lookup", 4)
	frames := 0
	runLoop(t, QueryInput{Provider: f.provider(t), Tools: tool.NewRegistry(bulkTool("Lookup", 500)), SystemReminder: dayOne,
		WorkingFrame: func(context.Context) string {
			frames++
			return "frame " + strings.Repeat("#", frames)
		}})
	for i, r := range f.requests() {
		if strings.Contains(string(r.cachedPrefix(t)), "frame #") || !strings.Contains(string(r.Messages), "frame #") {
			t.Fatalf("request %d: the frame is missing or cached", i)
		}
		if i > 0 && !bytes.HasPrefix(r.rendered(), f.requests()[i-1].cachedPrefix(t)) {
			t.Fatalf("request %d does not start with what request %d cached", i, i-1)
		}
	}
}
