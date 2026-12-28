package agentcore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// A steer enqueued on the Session mid-run (from the HTTP handler goroutine, so
// concurrently with the loop) is drained at the step boundary and reaches the
// next model request.
func TestSessionEnqueueSteersMidRun(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.Write([]byte(sse(
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu1","name":"Bash"}}`, ``,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"echo hi\"}"}}`, ``,
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, ``,
				`data: {"type":"message_stop"}`, ``,
			)))
			return
		}
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		if !strings.Contains(string(body), "operator: stay in scope") {
			t.Errorf("second request missing the steer")
		}
		w.Write([]byte(sse(
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`, ``,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`, ``,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, ``,
			`data: {"type":"message_stop"}`, ``,
		)))
	}))
	defer srv.Close()

	prov, _ := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "m"})
	s := NewSession(Options{
		Provider:       prov,
		SystemPrompt:   []string{"test"},
		Tools:          []tool.CoreTool{tool.NewBash()},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	})
	defer s.Close()

	// Enqueue before the loop reaches the first drain point; the dup is dropped.
	s.Enqueue("operator: stay in scope", "s1")
	s.Enqueue("operator: stay in scope", "s1")

	var term *harness.Terminal
	for ev, err := range s.Prompt(context.Background(), "go") {
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if ev.Kind == harness.KindResult {
			term = ev.Terminal
		}
	}
	if term == nil || term.Reason != harness.ReasonCompleted {
		t.Fatalf("terminal=%+v", term)
	}
	n := 0
	for _, m := range term.Messages {
		if strings.Contains(m.Text(), "operator: stay in scope") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("steer should appear once, got %d", n)
	}
}

// StopAfter on the Session ends the running Prompt cleanly after the current
// step, with no error.
func TestSessionStopAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte(sse(
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`, ``,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`, ``,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, ``,
			`data: {"type":"message_stop"}`, ``,
		)))
	}))
	defer srv.Close()

	prov, _ := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "m"})
	s := NewSession(Options{
		Provider:       prov,
		SystemPrompt:   []string{"test"},
		Tools:          []tool.CoreTool{tool.NewBash()},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	})
	defer s.Close()
	s.StopAfter()

	var term *harness.Terminal
	for ev, err := range s.Prompt(context.Background(), "go") {
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if ev.Kind == harness.KindResult {
			term = ev.Terminal
		}
	}
	if term == nil || term.Reason != harness.ReasonStopAfter || term.Err != nil {
		t.Fatalf("terminal=%+v", term)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}
