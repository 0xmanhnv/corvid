package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
)

type anthropicProvider struct{ cfg Config }

type anthropicSystemBlock struct {
	Type         string         `json:"type"`
	Text         string         `json:"text"`
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

type anthropicReq struct {
	Model         string                 `json:"model"`
	System        []anthropicSystemBlock `json:"system,omitempty"`
	Messages      []json.RawMessage      `json:"messages"`
	Tools         []anthropicTool        `json:"tools,omitempty"`
	MaxTokens     int                    `json:"max_tokens"`
	Temperature   *float64               `json:"temperature,omitempty"`
	StopSequences []string               `json:"stop_sequences,omitempty"`
	Thinking      *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig  *anthropicOutputConfig `json:"output_config,omitempty"`
	Stream        bool                   `json:"stream"`
}

// anthropicThinking is the "thinking":{"type":"enabled"|"disabled"} switch.
type anthropicThinking struct {
	Type         string                 `json:"type"`
	BlockBinding *anthropicBlockBinding `json:"block_binding,omitempty"`
}

// anthropicBlockBinding, with "drop_block", tells the API to drop a replayed
// thinking block whose preceding content changed rather than reject the turn. It
// goes with adaptive thinking only, and only with the thinking-binding beta
// header (see sendsPrefixOptOut): the API rejects it otherwise.
type anthropicBlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior"`
}

// anthropicOutputConfig carries the reasoning strength via
// "output_config":{"effort":"low"|"medium"|"high"|"max"}.
type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

func (p *anthropicProvider) buildBody(req CompletionRequest, stream bool) ([]byte, error) {
	return p.buildBodyFiltered(req, stream, false)
}

// buildBodyFiltered encodes the request. dropThinkingReplay forces the history
// out as if thinking were off (reasoning blocks stripped) while leaving the
// request's own thinking field untouched: it is the fallback for a
// preserved-thinking 400, where a replayed thinking block's prefix changed and
// re-sending without the blocks is the only server-agnostic way forward.
func (p *anthropicProvider) buildBodyFiltered(req CompletionRequest, stream, dropThinkingReplay bool) ([]byte, error) {
	maxTok := req.MaxTokens
	if maxTok == 0 {
		maxTok = 8192
	}
	// Effective thinking mode: a non-empty per-request override (req.Thinking)
	// wins over Config.ThinkingType. Thinking-type content blocks are replayed
	// only when thinking is on; with it off (no mode, or "disabled") they are
	// stripped so Anthropic does not reject the request. What goes on the wire
	// is decided separately (thinkingField): a "disabled" the endpoint never
	// asked for is left out rather than sent.
	thinkingType := p.cfg.thinkingField(req)
	thinkingEnabled := p.cfg.thinkingEnabled(req)
	replay := thinkingEnabled && !dropThinkingReplay
	cache := !req.DisableCache
	stableTTL, convTTL := cacheTTLs(req)
	msgs, err := anthropicMessages(mergeAdjacentSameRole(filterThinkingBlocks(req.Messages, replay)),
		cache, req.VolatileTail, convTTL)
	if err != nil {
		return nil, err
	}
	body := anthropicReq{
		Model:         p.cfg.Model,
		Messages:      msgs,
		MaxTokens:     maxTok,
		Temperature:   req.Temperature,
		StopSequences: req.Stop,
		Stream:        stream,
		System:        buildAnthropicSystem(req),
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, anthropicTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	// Tools render before the system prompt, so a breakpoint on the last tool
	// caches the tool list on its own: a request whose system prompt differs
	// (another role, an edited prompt) still reads the tools from the cache.
	// With the system and the two message breakpoints that makes four, the most
	// Anthropic accepts.
	if cache && len(body.Tools) > 0 {
		body.Tools[len(body.Tools)-1].CacheControl = cacheControl(stableTTL)
	}
	if thinkingType != "" {
		body.Thinking = &anthropicThinking{Type: thinkingType}
	}
	if effort := p.cfg.effort(req); effort != "" {
		body.OutputConfig = &anthropicOutputConfig{Effort: effort}
	}
	// Proactive opt-out: when thinking is on and the endpoint accepts the beta,
	// ask the API to drop a stale replayed block itself. Not sent on the fallback
	// re-send (replay already off, nothing to drop). The matching beta header is
	// set by send; the two must go out together, both gated on sendsPrefixOptOut.
	if replay && p.sendsPrefixOptOut(req) {
		body.Thinking.BlockBinding = &anthropicBlockBinding{PrefixMismatchBehavior: "drop_block"}
	}
	return json.Marshal(body)
}

// anthropicMessages encodes the conversation. With caching on (the default) it
// also marks two breakpoints, so a long tool loop reads its history from the
// cache instead of paying full price for it every turn:
//
//   - the tail: the last block before the volatile tail (working frame), i.e.
//     everything this request adds that the next one will send again;
//   - the previous tail: the end of the user message before the latest
//     assistant turn, which is where the previous request put its tail. Marking
//     it again guarantees the read, whatever the provider's lookback window.
//
// Thinking blocks, redacted ones included, can't carry a breakpoint; the mark
// moves to the block before.
// Together with the tools and system breakpoints this stays within Anthropic's
// limit of four. ttl is the lifetime of both marks ("" for the default).
func anthropicMessages(msgs []Message, cache bool, volatile int, ttl string) ([]json.RawMessage, error) {
	type pos struct{ m, b int }
	var marks []pos
	if cache {
		cacheable := func(p pos) bool {
			t := msgs[p.m].Content[p.b].Type
			return t != BlockThinking && t != BlockRedactedThinking
		}
		// stableBefore walks back from the block before (m, b), skipping skip
		// blocks and anything that can't carry a mark.
		stableBefore := func(m, b, skip int) (pos, bool) {
			for m >= 0 {
				for b--; b >= 0; b-- {
					p := pos{m, b}
					if skip > 0 {
						skip--
						continue
					}
					if cacheable(p) {
						return p, true
					}
				}
				m--
				if m >= 0 {
					b = len(msgs[m].Content)
				}
			}
			return pos{}, false
		}
		if n := len(msgs); n > 0 {
			if p, ok := stableBefore(n-1, len(msgs[n-1].Content), volatile); ok {
				marks = append(marks, p)
			}
			for a := n - 1; a > 0; a-- {
				if msgs[a].Role == RoleAssistant {
					if msgs[a-1].Role == RoleUser {
						if p, ok := stableBefore(a-1, len(msgs[a-1].Content), 0); ok && (len(marks) == 0 || p != marks[0]) {
							marks = append(marks, p)
						}
					}
					break
				}
			}
		}
	}
	out := make([]json.RawMessage, len(msgs))
	for i, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		var marked bool
		for _, p := range marks {
			marked = marked || p.m == i
		}
		if marked {
			var raw struct {
				Role    json.RawMessage   `json:"role"`
				Content []json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(b, &raw); err != nil {
				return nil, err
			}
			for _, p := range marks {
				if p.m == i {
					raw.Content[p.b] = withCacheControl(raw.Content[p.b], ttl)
				}
			}
			if b, err = json.Marshal(raw); err != nil {
				return nil, err
			}
		}
		out[i] = b
	}
	return out, nil
}

// withCacheControl adds "cache_control":{"type":"ephemeral"} to an encoded block
// (with "ttl" when one is given), leaving its other bytes as they were.
func withCacheControl(block json.RawMessage, ttl string) json.RawMessage {
	s := bytes.TrimSpace(block)
	if len(s) < 2 || s[len(s)-1] != '}' {
		return block
	}
	out := append([]byte{}, s[:len(s)-1]...)
	if len(bytes.TrimSpace(s[1:len(s)-1])) > 0 {
		out = append(out, ',')
	}
	if ttl != "" {
		return append(out, []byte(`"cache_control":{"type":"ephemeral","ttl":"`+ttl+`"}}`)...)
	}
	return append(out, []byte(`"cache_control":{"type":"ephemeral"}}`)...)
}

// buildAnthropicSystem splits the system prompt at DynamicBoundary, placing a
// cache breakpoint on the static prefix (FR-02.2). With no boundary (0, or one
// past the end) the whole prompt is the static prefix: a host that names no
// boundary still gets its system prompt cached. The split is the same with
// caching off, so turning the cache on or off never changes the prompt bytes.
func buildAnthropicSystem(req CompletionRequest) []anthropicSystemBlock {
	if len(req.System) == 0 {
		return nil
	}
	var cc map[string]any
	if !req.DisableCache {
		stable, _ := cacheTTLs(req)
		cc = cacheControl(stable)
	}
	b := staticBoundary(req)
	if b >= len(req.System) {
		return []anthropicSystemBlock{{Type: "text", Text: joinSystem(req.System), CacheControl: cc}}
	}
	return []anthropicSystemBlock{
		{Type: "text", Text: joinSystem(req.System[:b]), CacheControl: cc},
		{Type: "text", Text: joinSystem(req.System[b:])},
	}
}

func (p *anthropicProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		resp, err := p.post(ctx, req, true)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		defer resp.Body.Close()
		scan := newSSEScanner(resp.Body)
		for {
			_, data, serr := scan.next()
			if serr == io.EOF {
				return
			}
			if serr != nil {
				yield(StreamEvent{}, serr)
				return
			}
			if data == "" {
				continue
			}
			ev, ok, perr := parseAnthropicFrame(data)
			if perr != nil {
				yield(StreamEvent{}, perr)
				return
			}
			if !ok {
				continue
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// Complete performs a real non-streaming completion: it sends stream:false and
// parses the single JSON response from /v1/messages into a full assistant
// Message, returning it with the stop reason and normalized usage.
func (p *anthropicProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	resp, err := p.post(ctx, req, false)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	return parseAnthropicResponse(raw)
}

// post encodes req and sends it to /v1/messages, returning the 200 response for
// the caller to read. On a preserved-thinking 400 — a replayed thinking block
// whose preceding content changed, which corvid's per-turn history edits
// routinely cause — it rebuilds the body with the thinking blocks stripped from
// history and sends once more. That fallback needs no beta and works against any
// endpoint, so a thinking session always makes forward progress.
func (p *anthropicProvider) post(ctx context.Context, req CompletionRequest, stream bool) (*http.Response, error) {
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}
	optOut := p.sendsPrefixOptOut(req)
	body, err := p.buildBodyFiltered(req, stream, false)
	if err != nil {
		return nil, err
	}
	resp, err := p.send(ctx, body, accept, optOut)
	if err == nil || !isPreservedThinkingError(err) {
		return resp, err
	}
	retry, berr := p.buildBodyFiltered(req, stream, true)
	if berr != nil {
		return nil, err // keep the original 400 if the rebuild fails
	}
	return p.send(ctx, retry, accept, false)
}

// sendsPrefixOptOut reports whether req carries the thinking-binding opt-out.
func (p *anthropicProvider) sendsPrefixOptOut(req CompletionRequest) bool {
	return p.cfg.thinkingField(req) == "adaptive" && p.cfg.thinkingPrefixOptOut()
}

// send posts one encoded body with the Anthropic headers, adding the
// thinking-binding beta when optOut is set (it must accompany the request's
// prefix_mismatch_behavior field, which buildBodyFiltered sets on the same gate).
func (p *anthropicProvider) send(ctx context.Context, body []byte, accept string, optOut bool) (*http.Response, error) {
	return doStream(ctx, p.cfg, p.cfg.BaseURL+"/v1/messages", body, func(r *http.Request) {
		r.Header.Set("content-type", "application/json")
		r.Header.Set("x-api-key", p.cfg.APIKey)
		r.Header.Set("anthropic-version", p.cfg.APIVersion)
		r.Header.Set("accept", accept)
		if optOut {
			r.Header.Set("anthropic-beta", thinkingBindingBeta)
		}
	}, "anthropic")
}

// thinkingBindingBeta is the beta that turns on prefix_mismatch_behavior.
const thinkingBindingBeta = "thinking-binding-controls-2026-08-01"

// preservedThinkingMarkers are the phrases Anthropic's 400 uses when content
// before a replayed thinking block changed since the turn that produced it (the
// "preserved-thinking prefix check"). Matched case-insensitively and only
// alongside the word "thinking", so an unrelated 400 does not trigger the
// fallback.
var preservedThinkingMarkers = []string{
	"prefix",
	"preserv",  // preserved / preservation
	"expected", // "expected `thinking`" / "expected thinking block"
	"does not match",
	"doesn't match",
	"must match",
	"unchanged",
	"was modified",
	"has changed",
	"bound to a different conversation",
	"block_binding", // the opt-out itself was refused: go on without it
}

// isPreservedThinkingError reports whether err is the preserved-thinking 400 and
// so worth re-sending with the replayed thinking stripped. It requires an
// invalid-request rejection (CodeInvalidRequest, which an oversized/overflow 400
// is NOT — that classifies as CodeContextOverflow) whose body names the thinking
// feature and one of the prefix-mismatch markers; a double guard against
// LooksLikeOverflow keeps an overflow body from ever matching.
func isPreservedThinkingError(err error) bool {
	if !IsCode(err, CodeInvalidRequest) {
		return false
	}
	s := strings.ToLower(err.Error())
	if LooksLikeOverflow(s) || !strings.Contains(s, "thinking") {
		return false
	}
	for _, m := range preservedThinkingMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// parseAnthropicResponse decodes a non-streaming Messages API response into the
// neutral Message model. Anthropic already speaks the content-block shape, so
// text, thinking, redacted_thinking and tool_use blocks map across directly.
//
// A response the output limit ended (stop_reason "max_tokens") whose last
// block is a tool call was cut inside that call: its input arrives as a
// well-formed object holding only the arguments that were complete. The block
// is marked Truncated so the caller does not run it.
func parseAnthropicResponse(raw []byte) (Message, string, Usage, error) {
	var r struct {
		Type    string `json:"type"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
			Data      string          `json:"data"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *anthropicUsage `json:"usage"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Message{}, "", Usage{}, fmt.Errorf("anthropic: decode response: %w (body: %s)", err, truncate(string(raw), 500))
	}
	if r.Error != nil || r.Type == "error" {
		msg := "error response"
		if r.Error != nil {
			msg = r.Error.Message
		}
		return Message{}, "", Usage{}, providerError("anthropic", msg)
	}
	var usage Usage
	if r.Usage != nil {
		usage = r.Usage.norm()
	}
	var blocks []ContentBlock
	for _, b := range r.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				blocks = append(blocks, TextBlock(b.Text))
			}
		case "thinking":
			blocks = append(blocks, ContentBlock{Type: BlockThinking, Thinking: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			blocks = append(blocks, ContentBlock{Type: BlockRedactedThinking, Data: b.Data})
		case "tool_use":
			in := b.Input
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			blocks = append(blocks, ContentBlock{Type: BlockToolUse, ID: b.ID, Name: b.Name, Input: in})
		}
	}
	if n := len(blocks); r.StopReason == "max_tokens" && n > 0 && blocks[n-1].Type == BlockToolUse {
		blocks[n-1].Truncated = true
	}
	return Message{Role: RoleAssistant, Content: blocks}, r.StopReason, usage, nil
}

func parseAnthropicFrame(data string) (StreamEvent, bool, error) {
	var f struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
			Data string `json:"data"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage   *anthropicUsage `json:"usage"`
		Message struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return StreamEvent{}, false, nil // tolerate non-JSON keepalives
	}
	switch f.Type {
	case "message_start":
		if f.Message.Usage != nil {
			// Anthropic reports the full input side (input + cache read/creation) in
			// BOTH message_start and message_delta — the two ECHO it rather than
			// partition it. Both events therefore carry the input side, and
			// Usage.MergeEcho (not Add) is what keeps it from doubling: it takes the
			// max per echoed field and accumulates only output. Do NOT "fix" this by
			// making message_delta output-only again — Anthropic-compatible
			// emulations report zeros here and the real input counts only in
			// message_delta, and dropping the delta's input side meters them at 0.
			//
			// The initial output_tokens here is a placeholder (≈1), so drop it: it is
			// not an echo of anything and MergeEcho would add it to the real count.
			u := f.Message.Usage.norm()
			u.OutputTokens = 0
			return StreamEvent{Type: SEMessageStart, Usage: u}, true, nil
		}
	case "content_block_start":
		switch f.ContentBlock.Type {
		case "tool_use":
			return StreamEvent{Type: SEToolUseStart, ToolID: f.ContentBlock.ID, ToolName: f.ContentBlock.Name}, true, nil
		case "redacted_thinking":
			// The whole block arrives in its start frame; it has no deltas.
			return StreamEvent{Type: SERedactedThinking, Text: f.ContentBlock.Data}, true, nil
		}
	case "content_block_delta":
		switch f.Delta.Type {
		case "text_delta":
			return StreamEvent{Type: SETextDelta, Text: f.Delta.Text}, true, nil
		case "thinking_delta":
			return StreamEvent{Type: SEThinkingDelta, Text: f.Delta.Thinking}, true, nil
		case "signature_delta":
			return StreamEvent{Type: SEThinkingSignature, Text: f.Delta.Signature}, true, nil
		case "input_json_delta":
			return StreamEvent{Type: SEToolInputJSON, Text: f.Delta.PartialJSON}, true, nil
		}
	case "message_delta":
		ev := StreamEvent{Type: SEMessageDelta, StopReason: f.Delta.StopReason}
		if f.Usage != nil {
			// Output plus the input side. Real Anthropic re-echoes the input counts
			// from message_start (the accumulator deduplicates echoed fields with
			// max, so nothing doubles); Anthropic-compatible emulations that report
			// zeros in message_start get their real input counts recovered here.
			ev.Usage = f.Usage.norm()
		}
		return ev, true, nil
	case "message_stop":
		return StreamEvent{Type: SEMessageStop}, true, nil
	case "error":
		msg := "stream error"
		if f.Error != nil {
			msg = f.Error.Message
		}
		return StreamEvent{}, false, providerError("anthropic", msg)
	}
	return StreamEvent{}, false, nil
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// norm maps Anthropic usage to the canonical Usage. InputTokens is the TOTAL input
// INCLUDING cached tokens (OpenAI-style: prompt_tokens semantics) — Anthropic's raw
// input_tokens counts only the non-cached portion, so cache read+creation are folded
// in. CacheReadTokens/CacheWriteTokens are the cached SUBSET (⊆ InputTokens).
func (u anthropicUsage) norm() Usage {
	return Usage{
		InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

// filterThinkingBlocks normalizes message history before it is sent to the
// Anthropic Messages API. It strips thinking and redacted_thinking content
// blocks when thinking is disabled (Anthropic rejects replayed reasoning blocks
// without the thinking parameter enabled), and drops any message left with no content blocks —
// Anthropic rejects an empty content array. An empty message arrives here two
// ways: a thinking-only turn that collapses to empty once thinking is stripped,
// or an empty/truncated assistant turn (only reasoning, or nothing) that was
// recorded with no text or tool_use. (A thinking-only turn WITH thinking
// enabled keeps its thinking block — that is valid content and must be
// replayed.)
//
// It also clears ContentBlock.ThoughtSignature, which belongs to Gemini's
// OpenAI-compatible endpoint. anthropicReq.Messages is []Message, so
// ContentBlock is marshaled straight onto the Anthropic wire and any populated
// field becomes a key inside a tool_use block — Anthropic answers an unknown key
// with "Extra inputs are not permitted". That history is reachable: transcripts
// persist llm.Message verbatim, so a session recorded against Gemini and then
// resumed (or summarized, or handed to a subagent) with an Anthropic provider
// would fail on every turn. ContentBlock.ToolError is cleared for the same
// reason: it is local metadata on a tool_result block.
func filterThinkingBlocks(msgs []Message, thinkingEnabled bool) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		content := m.Content
		if !thinkingEnabled {
			filtered := make([]ContentBlock, 0, len(content))
			for _, b := range content {
				if b.Type != BlockThinking && b.Type != BlockRedactedThinking {
					filtered = append(filtered, b)
				}
			}
			content = filtered
		}
		if len(content) == 0 {
			continue // empty content array is rejected by Anthropic — drop it
		}
		content = stripLocalFields(content)
		if len(content) == len(m.Content) && sameBacking(content, m.Content) {
			out = append(out, m)
		} else {
			out = append(out, Message{Role: m.Role, Content: content})
		}
	}
	return out
}

// stripLocalFields clears the block fields that must never reach the Anthropic
// wire: ThoughtSignature (Gemini's state, see above), ToolError (local metadata
// about a failed call), and ReasoningID / ReasoningEncrypted (an OpenAI
// Responses reasoning item carried on a thinking block). Each would become an
// unknown key on the Anthropic wire — ContentBlock is marshaled straight into
// anthropicReq — and draw "Extra inputs are not permitted" on a transcript
// recorded against another provider and resumed here. It copies only when at
// least one is set, so untouched history keeps sharing its backing array.
// Callers own the returned slice; the input is never mutated — it belongs to the
// caller's conversation state and must survive the request unchanged.
func stripLocalFields(content []ContentBlock) []ContentBlock {
	set := func(b ContentBlock) bool {
		return b.ThoughtSignature != "" || b.ToolError != nil || b.ReasoningID != "" || b.ReasoningEncrypted != ""
	}
	idx := -1
	for i, b := range content {
		if set(b) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return content
	}
	out := make([]ContentBlock, len(content))
	copy(out, content)
	for i := idx; i < len(out); i++ {
		out[i].ThoughtSignature = ""
		out[i].ToolError = nil
		out[i].ReasoningID = ""
		out[i].ReasoningEncrypted = ""
	}
	return out
}

// sameBacking reports whether two slices share their first element's address,
// i.e. whether a normalization step above returned the input untouched.
func sameBacking(a, b []ContentBlock) bool {
	return len(a) == 0 || len(b) == 0 || &a[0] == &b[0]
}

// mergeAdjacentSameRole coalesces consecutive same-role messages into one by
// concatenating their content blocks. Anthropic requires messages to alternate
// user/assistant; dropping an empty turn in filterThinkingBlocks can leave two
// adjacent user messages (e.g. a tool result followed by a resume nudge, once
// the empty assistant between them is gone), which the API would reject with
// "roles must alternate". Merging preserves alternation without losing content.
// A fresh content slice is built on merge so the caller's message backing
// arrays are never mutated.
func mergeAdjacentSameRole(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			merged := make([]ContentBlock, 0, len(out[n-1].Content)+len(m.Content))
			merged = append(merged, out[n-1].Content...)
			merged = append(merged, m.Content...)
			out[n-1].Content = merged
			continue
		}
		out = append(out, m)
	}
	return out
}
