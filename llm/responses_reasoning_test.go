package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureResponses stands in for the Responses endpoint: it records every
// request body it receives and answers each with the given canned reply.
func captureResponses(t *testing.T, reply string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("request body not JSON: %v", err)
		}
		bodies = append(bodies, m)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	return srv, &bodies
}

// inputItems extracts the Responses "input" array from a captured body.
func inputItems(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["input"].([]any)
	if !ok {
		t.Fatalf("no input array in body: %v", body)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("input item not an object: %v", it)
		}
		out = append(out, m)
	}
	return out
}

// TestResponsesReasoningReplayedNextTurn proves the whole contract end to end:
// a reasoning item returned on turn 1 (opaque encrypted_content) is captured on
// the assembled message, and on turn 2 it is replayed in the request input as a
// reasoning item — with its id, its encrypted_content and before the tool call
// it preceded. It also asserts turn 1 asked the API for the opaque reasoning
// (include=reasoning.encrypted_content).
func TestResponsesReasoningReplayedNextTurn(t *testing.T) {
	reply := `{"status":"completed","output":[` +
		`{"type":"reasoning","id":"rs_abc","encrypted_content":"ENC==","summary":[{"type":"summary_text","text":"the plan"}]},` +
		`{"type":"function_call","call_id":"call_1","name":"Bash","arguments":"{\"command\":\"ls\"}"}],` +
		`"usage":{"input_tokens":5,"output_tokens":3}}`
	srv, bodies := captureResponses(t, reply)
	defer srv.Close()

	p, _ := NewProvider(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "gpt-5", ReasoningEffort: "high"})

	// Turn 1.
	msg, stop, _, err := p.Complete(context.Background(), CompletionRequest{System: []string{"sys"}, Messages: []Message{UserText("go")}})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if stop != "tool_use" {
		t.Fatalf("turn 1 stop=%q", stop)
	}
	var think *ContentBlock
	for i := range msg.Content {
		if msg.Content[i].Type == BlockThinking {
			think = &msg.Content[i]
		}
	}
	if think == nil {
		t.Fatalf("turn 1 produced no thinking block: %+v", msg.Content)
	}
	if think.ReasoningID != "rs_abc" || think.ReasoningEncrypted != "ENC==" || think.Thinking != "the plan" {
		t.Fatalf("thinking block lost reasoning payload: %+v", *think)
	}

	// Turn 1 must have asked for the opaque reasoning.
	if inc, _ := (*bodies)[0]["include"].([]any); len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
		t.Fatalf("turn 1 include=%v, want [reasoning.encrypted_content]", (*bodies)[0]["include"])
	}

	// Turn 2: resume with the assistant turn and a tool result.
	history := []Message{
		UserText("go"),
		msg,
		{Role: RoleUser, Content: []ContentBlock{ToolResultText("call_1", "a.txt", false)}},
	}
	if _, _, _, err := p.Complete(context.Background(), CompletionRequest{System: []string{"sys"}, Messages: history}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	items := inputItems(t, (*bodies)[1])
	reasonIdx, callIdx := -1, -1
	for i, it := range items {
		switch it["type"] {
		case "reasoning":
			reasonIdx = i
			if it["id"] != "rs_abc" {
				t.Fatalf("replayed reasoning id=%v", it["id"])
			}
			if it["encrypted_content"] != "ENC==" {
				t.Fatalf("replayed reasoning encrypted_content=%v", it["encrypted_content"])
			}
			sum, ok := it["summary"].([]any)
			if !ok || len(sum) != 1 {
				t.Fatalf("replayed reasoning summary=%v", it["summary"])
			}
			if part := sum[0].(map[string]any); part["type"] != "summary_text" || part["text"] != "the plan" {
				t.Fatalf("replayed summary part=%v", part)
			}
		case "function_call":
			callIdx = i
		}
	}
	if reasonIdx < 0 {
		t.Fatalf("turn 2 input did not replay the reasoning item: %v", items)
	}
	if callIdx < 0 || reasonIdx > callIdx {
		t.Fatalf("reasoning item must precede the function_call (reason=%d call=%d)", reasonIdx, callIdx)
	}
}

// TestResponsesReasoningStreamingReplay checks the streaming path: a reasoning
// item whose opaque payload arrives on response.output_item.done is accumulated
// onto the thinking block (even though its text came through summary deltas).
func TestResponsesReasoningStreamingReplay(t *testing.T) {
	body := sse2(
		event("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"weighing"}`),
		event("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_s","encrypted_content":"SENC=="}}`),
		event("response.output_text.delta", `{"type":"response.output_text.delta","delta":"done"}`),
		event("response.completed", `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`),
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	p, _ := NewProvider(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m", ReasoningEffort: "medium"})
	acc := NewAccumulator()
	for ev, err := range p.Stream(context.Background(), CompletionRequest{Messages: []Message{UserText("go")}}) {
		if err != nil {
			t.Fatalf("stream err: %v", err)
		}
		acc.Add(ev)
	}
	msg := acc.Message()
	var think *ContentBlock
	for i := range msg.Content {
		if msg.Content[i].Type == BlockThinking {
			think = &msg.Content[i]
		}
	}
	if think == nil {
		t.Fatalf("no thinking block: %+v", msg.Content)
	}
	if think.Thinking != "weighing" || think.ReasoningID != "rs_s" || think.ReasoningEncrypted != "SENC==" {
		t.Fatalf("streamed reasoning block=%+v", *think)
	}
	if msg.Text() != "done" {
		t.Fatalf("text=%q", msg.Text())
	}
}

// TestResponsesPromptCacheKeyStable proves a prompt_cache_key is sent and is
// constant across the turns of one session, and that a session with a different
// cached prefix gets a different key.
func TestResponsesPromptCacheKeyStable(t *testing.T) {
	reply := `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
	srv, bodies := captureResponses(t, reply)
	defer srv.Close()

	tools := []ToolSchema{{Name: "Bash", InputSchema: map[string]any{}}}
	p, _ := NewProvider(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "gpt-5"})
	// Two turns of the same session (same system + tools).
	for _, msgs := range [][]Message{{UserText("one")}, {UserText("one"), {Role: RoleAssistant, Content: []ContentBlock{TextBlock("ok")}}, UserText("two")}} {
		if _, _, _, err := p.Complete(context.Background(), CompletionRequest{System: []string{"sys"}, Tools: tools, Messages: msgs}); err != nil {
			t.Fatalf("turn: %v", err)
		}
	}
	k0, _ := (*bodies)[0]["prompt_cache_key"].(string)
	k1, _ := (*bodies)[1]["prompt_cache_key"].(string)
	if k0 == "" {
		t.Fatalf("no prompt_cache_key sent")
	}
	if k0 != k1 {
		t.Fatalf("prompt_cache_key changed across turns: %q vs %q", k0, k1)
	}

	// A different prefix (extra system segment) yields a different key.
	if _, _, _, err := p.Complete(context.Background(), CompletionRequest{System: []string{"sys", "more"}, DynamicBoundary: 2, Tools: tools, Messages: []Message{UserText("x")}}); err != nil {
		t.Fatalf("other session: %v", err)
	}
	if k2, _ := (*bodies)[2]["prompt_cache_key"].(string); k2 == k0 {
		t.Fatalf("different prefix shares cache key %q", k2)
	}

	// An explicit host key wins verbatim.
	pe, _ := NewProvider(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "gpt-5", PromptCacheKey: "sess-42"})
	if _, _, _, err := pe.Complete(context.Background(), CompletionRequest{System: []string{"sys"}, Messages: []Message{UserText("x")}}); err != nil {
		t.Fatalf("explicit key: %v", err)
	}
	if k := (*bodies)[3]["prompt_cache_key"]; k != "sess-42" {
		t.Fatalf("explicit prompt_cache_key=%v, want sess-42", k)
	}
}

// TestResponsesReasoningDisabled proves the opt-out is byte-for-byte the old
// behaviour: no include field on the request, and a stored reasoning item is
// NOT replayed.
func TestResponsesReasoningDisabled(t *testing.T) {
	reply := `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
	srv, bodies := captureResponses(t, reply)
	defer srv.Close()

	p, _ := NewProvider(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m", ReasoningEffort: "high", DisableResponsesReasoning: true})
	history := []Message{
		UserText("go"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Thinking: "plan", ReasoningID: "rs_x", ReasoningEncrypted: "ENC=="},
			{Type: BlockToolUse, ID: "c1", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultText("c1", "a.txt", false)}},
	}
	if _, _, _, err := p.Complete(context.Background(), CompletionRequest{Messages: history}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, ok := (*bodies)[0]["include"]; ok {
		t.Fatalf("include sent while reasoning disabled: %v", (*bodies)[0]["include"])
	}
	for _, it := range inputItems(t, (*bodies)[0]) {
		if it["type"] == "reasoning" {
			t.Fatalf("reasoning item replayed while disabled: %v", it)
		}
	}
}

// TestReasoningBlockDoesNotLeakToOtherFormats proves the reasoning fields reach
// ONLY the Responses wire: a thinking block carrying ReasoningID/
// ReasoningEncrypted produces byte-identical Chat Completions and Anthropic
// requests to the same history without those fields, and neither body mentions
// the opaque payload.
func TestReasoningBlockDoesNotLeakToOtherFormats(t *testing.T) {
	withReasoning := []Message{
		UserText("go"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Thinking: "t", ReasoningID: "rs_x", ReasoningEncrypted: "ENC=="},
			{Type: BlockToolUse, ID: "c1", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultText("c1", "a.txt", false)}},
	}
	plain := []Message{
		UserText("go"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Thinking: "t"},
			{Type: BlockToolUse, ID: "c1", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultText("c1", "a.txt", false)}},
	}

	// Chat Completions.
	oa := &openaiProvider{cfg: Config{Format: FormatOpenAI, Model: "m", ReasoningEffort: "high"}}
	a, err := oa.buildBody(CompletionRequest{Messages: withReasoning}, false)
	if err != nil {
		t.Fatalf("openai buildBody: %v", err)
	}
	b, err := oa.buildBody(CompletionRequest{Messages: plain}, false)
	if err != nil {
		t.Fatalf("openai buildBody: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("Chat Completions body changed by reasoning fields:\n%s\n%s", a, b)
	}
	if strings.Contains(string(a), "reasoning_encrypted") || strings.Contains(string(a), "ENC==") || strings.Contains(string(a), "reasoning_id") {
		t.Fatalf("reasoning payload leaked into Chat Completions: %s", a)
	}

	// Anthropic (thinking enabled so the block is kept).
	an := &anthropicProvider{cfg: Config{Format: FormatAnthropic, Model: "m", APIVersion: "2023-06-01", ThinkingType: "enabled"}}
	a2, err := an.buildBody(CompletionRequest{Messages: withReasoning}, false)
	if err != nil {
		t.Fatalf("anthropic buildBody: %v", err)
	}
	b2, err := an.buildBody(CompletionRequest{Messages: plain}, false)
	if err != nil {
		t.Fatalf("anthropic buildBody: %v", err)
	}
	if string(a2) != string(b2) {
		t.Fatalf("Anthropic body changed by reasoning fields:\n%s\n%s", a2, b2)
	}
	if strings.Contains(string(a2), "reasoning_encrypted") || strings.Contains(string(a2), "ENC==") || strings.Contains(string(a2), "reasoning_id") {
		t.Fatalf("reasoning payload leaked into Anthropic: %s", a2)
	}
}
