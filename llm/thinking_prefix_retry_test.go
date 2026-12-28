package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// anthropicOKStream is a minimal valid Messages stream: one text block, then the
// end-of-turn and stop frames.
const anthropicOKStream = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

// collectAnthropicStream drives a provider's Stream to completion, returning the
// assembled text and the terminal error (nil on success).
func collectAnthropicStream(p Provider, req CompletionRequest) (string, error) {
	acc := NewAccumulator()
	for ev, err := range p.Stream(context.Background(), req) {
		if err != nil {
			return acc.Message().Text(), err
		}
		acc.Add(ev)
	}
	return acc.Message().Text(), nil
}

// thinkingHistory is a conversation whose assistant turn carries a thinking
// block, so a thinking-enabled request replays it (and the fallback can strip it).
func thinkingHistory() []Message {
	return []Message{
		UserText("go"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Thinking: "plan", Signature: "sig"},
			{Type: BlockToolUse, ID: "t1", Name: "Read", Input: json.RawMessage(`{"path":"a"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultText("t1", "ok", false)}},
	}
}

// A preserved-thinking 400 on the first attempt is retried exactly once with the
// replayed thinking stripped from history, and then succeeds.
func TestAnthropicPreservedThinkingRetry(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := readAllString(r)
		mu.Lock()
		bodies = append(bodies, raw)
		n := len(bodies)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error",` +
				`"message":"messages.1.content.0: the content before the replayed thinking block does not match the prefix it was produced with; expected thinking block prefix unchanged"}}`))
			return
		}
		w.Write([]byte(anthropicOKStream))
	}))
	defer srv.Close()

	p, _ := NewProvider(Config{Format: FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "m",
		ThinkingType: "enabled", RetryInterval: time.Millisecond})
	text, err := collectAnthropicStream(p, CompletionRequest{Messages: thinkingHistory()})
	if err != nil || text != "ok" {
		t.Fatalf("text=%q err=%v; want a successful retry", text, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("server saw %d requests, want exactly 2 (400 then the stripped retry)", len(bodies))
	}
	if !strings.Contains(bodies[0], `"type":"thinking"`) {
		t.Fatalf("first attempt should replay the thinking block: %s", bodies[0])
	}
	if strings.Contains(bodies[1], `"type":"thinking"`) {
		t.Fatalf("retry must drop the thinking block from history: %s", bodies[1])
	}
	if !strings.Contains(bodies[1], `"type":"tool_use"`) {
		t.Fatalf("retry must keep the rest of the turn (tool_use): %s", bodies[1])
	}
}

// An unrelated 400 (nothing to do with thinking) is not retried and surfaces as
// an invalid-request error, as before.
func TestAnthropicUnrelatedBadRequestNotRetried(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages: at least one message is required"}}`))
	}))
	defer srv.Close()

	p, _ := NewProvider(Config{Format: FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "m",
		ThinkingType: "enabled", RetryInterval: time.Millisecond})
	_, err := collectAnthropicStream(p, CompletionRequest{Messages: thinkingHistory()})
	if !IsCode(err, CodeInvalidRequest) {
		t.Fatalf("err=%v (code %q), want CodeInvalidRequest", err, CodeOf(err))
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("server saw %d requests, want exactly 1 (no thinking retry)", calls)
	}
}

// isPreservedThinkingError matches only the preserved-thinking 400: it needs the
// invalid-request code, the thinking feature named, and a prefix-mismatch marker,
// and never matches an overflow, auth or generic 400.
func TestIsPreservedThinkingError(t *testing.T) {
	mk := func(code Code, msg string) error { return NewError(code, msg) }
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"prefix mismatch", mk(CodeInvalidRequest, "anthropic: status 400: the content before the thinking block does not match the required prefix"), true},
		{"expected thinking", mk(CodeInvalidRequest, "anthropic: status 400: expected `thinking` block; the preceding content was modified"), true},
		{"as documented", mk(CodeInvalidRequest, "anthropic: status 400: messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."), true},
		{"opt-out refused", mk(CodeInvalidRequest, "anthropic: status 400: thinking.adaptive.block_binding: Extra inputs are not permitted"), true},
		{"thinking but no marker", mk(CodeInvalidRequest, "anthropic: status 400: thinking is not supported for this model"), false},
		{"marker but no thinking", mk(CodeInvalidRequest, "anthropic: status 400: the system prefix does not match"), false},
		{"overflow with prefix word", mk(CodeContextOverflow, "anthropic: status 400: prompt is too long and the thinking prefix does not match"), false},
		{"auth", mk(CodeAuth, "anthropic: status 401: invalid x-api-key"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isPreservedThinkingError(c.err); got != c.want {
				t.Fatalf("isPreservedThinkingError = %v, want %v", got, c.want)
			}
		})
	}
}

// The proactive opt-out (field + beta header) is sent only when the endpoint is
// trusted for the beta: off by default against a third-party base URL, on when
// ThinkingPrefixOptOut is set.
func TestAnthropicThinkingPrefixOptOut(t *testing.T) {
	run := func(thinking string, optOut bool) (beta string, body string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			beta = r.Header.Get("anthropic-beta")
			body, _ = readAllString(r)
			w.Write([]byte(anthropicOKStream))
		}))
		defer srv.Close()
		p, _ := NewProvider(Config{Format: FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "m",
			ThinkingType: thinking, ThinkingPrefixOptOut: optOut, RetryInterval: time.Millisecond})
		if text, err := collectAnthropicStream(p, CompletionRequest{Messages: thinkingHistory()}); err != nil || text != "ok" {
			t.Fatalf("text=%q err=%v", text, err)
		}
		return beta, body
	}

	// Default (untrusted base URL, not configured): no opt-out.
	if beta, body := run("adaptive", false); beta != "" || strings.Contains(body, "prefix_mismatch_behavior") {
		t.Fatalf("opt-out leaked to an untrusted endpoint: beta=%q body=%s", beta, body)
	}
	// Explicitly enabled: both the header and the field go out together.
	if beta, body := run("adaptive", true); beta != thinkingBindingBeta ||
		!strings.Contains(body, `"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`) {
		t.Fatalf("opt-out not sent when configured: beta=%q body=%s", beta, body)
	}
	// The API takes it with adaptive thinking only.
	if beta, body := run("enabled", true); beta != "" || strings.Contains(body, "block_binding") {
		t.Fatalf("opt-out sent without adaptive thinking: beta=%q body=%s", beta, body)
	}
}

// readAllString reads and returns a request body as a string.
func readAllString(r *http.Request) (string, error) {
	b, err := io.ReadAll(r.Body)
	return string(b), err
}
