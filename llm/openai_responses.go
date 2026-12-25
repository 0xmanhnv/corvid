package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
)

// openaiResponsesProvider speaks the OpenAI Responses API (POST /v1/responses),
// a different wire protocol from Chat Completions: the system prompt is a
// top-level `instructions`, history is a flat `input` array of items
// (message / function_call / function_call_output), tools are flattened, the
// output cap is `max_output_tokens`, reasoning strength is `reasoning.effort`,
// and streaming uses many named SSE events (response.output_text.delta, …)
// instead of choices[].delta. It translates all of that to and from the neutral
// content-block model so the harness is unchanged.
//
// It is stateless: store is false and the full history is sent every call, so it
// composes with the host's own transcript/compaction (no previous_response_id).
type openaiResponsesProvider struct{ cfg Config }

// ---- request ----

type orReq struct {
	Model           string        `json:"model"`
	Instructions    string        `json:"instructions,omitempty"`
	Input           []orInputItem `json:"input"`
	Tools           []orTool      `json:"tools,omitempty"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	Reasoning       *orReasoning  `json:"reasoning,omitempty"`
	// Include asks the API to return extra fields on the response. With
	// store:false, "reasoning.encrypted_content" makes it emit the opaque
	// reasoning payload on each reasoning item, which is what lets the chain of
	// thought be replayed on the next turn (see buildBody / toResponsesInput).
	Include []string `json:"include,omitempty"`
	// PromptCacheKey is a stable per-session routing hint. OpenAI uses it to keep
	// the turns of one conversation on the same cache node so the shared prefix
	// is read from cache instead of re-billed (see Config.promptCacheKey).
	PromptCacheKey string   `json:"prompt_cache_key,omitempty"`
	Temperature    *float64 `json:"temperature,omitempty"`
	Stream         bool     `json:"stream"`
	Store          bool     `json:"store"`
}

type orReasoning struct {
	Effort string `json:"effort"`
}

// orInputItem is a union: a message (Role+Content string, no Type), a typed
// function_call / function_call_output item, or a reasoning item replayed for
// cross-turn continuity. omitempty keeps each shape minimal so the API sees
// exactly one well-formed variant per item; the reasoning variant has its own
// shape (summary parts) and is emitted by MarshalJSON.
type orInputItem struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   string `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`

	// Reasoning-item fields (Type == "reasoning"), replayed so a reasoning model
	// keeps its chain of thought across turns. ID is the item id; Encrypted is
	// the opaque reasoning the API returned under
	// include=reasoning.encrypted_content; Summary is its human-readable summary.
	// They are "-" so the plain (message / function_call) encoding is byte-for-
	// byte unchanged; MarshalJSON emits them only for the reasoning variant.
	ID        string `json:"-"`
	Encrypted string `json:"-"`
	Summary   string `json:"-"`
}

// MarshalJSON emits a reasoning item in the API's own shape
// ({type,id,encrypted_content,summary:[{type:"summary_text",text}]}); every
// other variant marshals exactly as the struct tags describe, so the
// message/function_call/function_call_output bytes are unchanged.
func (it orInputItem) MarshalJSON() ([]byte, error) {
	if it.Type != "reasoning" {
		type plain orInputItem
		return json.Marshal(plain(it))
	}
	type summaryPart struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	// summary is always an array (possibly empty); the API carries the opaque
	// state in encrypted_content, so an empty summary still round-trips.
	summary := []summaryPart{}
	if it.Summary != "" {
		summary = append(summary, summaryPart{Type: "summary_text", Text: it.Summary})
	}
	return json.Marshal(struct {
		Type      string        `json:"type"`
		ID        string        `json:"id,omitempty"`
		Encrypted string        `json:"encrypted_content,omitempty"`
		Summary   []summaryPart `json:"summary"`
	}{"reasoning", it.ID, it.Encrypted, summary})
}

type orTool struct {
	Type        string         `json:"type"` // "function"
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

func (p *openaiResponsesProvider) buildBody(req CompletionRequest, stream bool) ([]byte, error) {
	// The Responses input has no shape for an image or document block; reject it
	// rather than drop it, so the caller can fall back to a vision-capable model.
	if hasVisionBlock(req.Messages) {
		return nil, errUnsupportedVision()
	}
	replay := !p.cfg.DisableResponsesReasoning
	body := orReq{
		Model:           p.cfg.Model,
		Instructions:    joinSystem(req.System),
		Input:           toResponsesInput(req.Messages, replay),
		MaxOutputTokens: req.MaxTokens,
		Temperature:     req.Temperature,
		Stream:          stream,
		Store:           false, // stateless: full history sent each call
	}
	// reasoning.effort is the Responses equivalent of reasoning_effort. A
	// per-request "disabled" suppresses it; otherwise
	// send it only when configured.
	if effort := p.cfg.effort(req); req.Thinking != "disabled" && effort != "" {
		body.Reasoning = &orReasoning{Effort: effort}
		// Ask the API to return the opaque reasoning on each reasoning item so
		// it can be replayed next turn (store:false has no server-side state to
		// fall back on). Only sent alongside a reasoning request, and only when
		// the feature is on, so an endpoint that takes neither reasoning nor this
		// include field is never handed it.
		if replay {
			body.Include = []string{"reasoning.encrypted_content"}
		}
	}
	// A stable per-session cache key keeps the turns of one conversation on the
	// same cache node so the shared prefix is read back instead of re-billed.
	// Gated on the existing cache opt-out; derived so no host change is needed.
	if !req.DisableCache {
		if k := p.cfg.promptCacheKey(req); k != "" {
			body.PromptCacheKey = k
		}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, orTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.InputSchema})
	}
	return json.Marshal(body)
}

// toResponsesInput flattens neutral messages into Responses input items: text
// becomes a role message (string content), tool_use becomes a function_call, and
// tool_result becomes a function_call_output.
//
// A thinking block is replayed as a reasoning item ONLY when it carries the
// API's opaque reasoning (ReasoningEncrypted / ReasoningID, set by a reasoning
// model's reply) and replay is on: that is what the Responses API needs to
// continue a chain of thought across turns under store:false. A plain thinking
// block (a summary with no opaque payload) is dropped, as is everything when
// replay is off — the pre-reasoning behaviour, byte-for-byte.
func toResponsesInput(msgs []Message, replay bool) []orInputItem {
	var out []orInputItem
	for _, m := range msgs {
		role := string(m.Role)
		var text strings.Builder
		// flushText emits accumulated text as a role message, preserving block
		// order: a text block that precedes a tool_use/tool_result must appear
		// before that item in the input array, not after it.
		flushText := func() {
			if s := text.String(); s != "" {
				out = append(out, orInputItem{Role: role, Content: s})
				text.Reset()
			}
		}
		for _, b := range m.Content {
			switch b.Type {
			case BlockText:
				text.WriteString(b.Text)
			case BlockThinking:
				// Keep it before the message/function_call it precedes.
				if replay && (b.ReasoningEncrypted != "" || b.ReasoningID != "") {
					flushText()
					out = append(out, orInputItem{Type: "reasoning", ID: b.ReasoningID, Encrypted: b.ReasoningEncrypted, Summary: b.Thinking})
				}
			case BlockToolUse:
				flushText()
				args := string(b.Input)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				out = append(out, orInputItem{Type: "function_call", CallID: b.ID, Name: b.Name, Arguments: args})
			case BlockToolResult:
				flushText()
				out = append(out, orInputItem{Type: "function_call_output", CallID: b.ToolUseID, Output: flattenText(b.Content)})
			}
		}
		flushText()
	}
	return out
}

func (p *openaiResponsesProvider) setHeaders(r *http.Request) {
	r.Header.Set("content-type", "application/json")
	r.Header.Set("authorization", "Bearer "+p.cfg.APIKey)
}

// ---- streaming ----

func (p *openaiResponsesProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		body, err := p.buildBody(req, true)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		resp, err := doStream(ctx, p.cfg, p.cfg.BaseURL+"/responses", body, func(r *http.Request) {
			p.setHeaders(r)
			r.Header.Set("accept", "text/event-stream")
		}, "openai-responses")
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		defer resp.Body.Close()
		scan := newSSEScanner(resp.Body)
		for {
			event, data, serr := scan.next()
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
			ev, ok, perr := parseResponsesFrame(event, data)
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

// parseResponsesFrame maps one named Responses SSE event to a neutral
// StreamEvent. Unrecognized events (response.created, *.in_progress, item.done,
// content_part.*, etc.) return ok=false and are skipped.
func parseResponsesFrame(event, data string) (StreamEvent, bool, error) {
	// The event name is authoritative; some gateways omit the SSE `event:` line
	// and put the discriminator only in the JSON `type` field, so fall back to it.
	var f struct {
		Type string `json:"type"`
		// output_item.added: item carries the function_call id/name.
		// output_item.done: a reasoning item carries its id and (when
		// include=reasoning.encrypted_content was requested) encrypted_content.
		Item struct {
			Type             string `json:"type"`
			CallID           string `json:"call_id"`
			Name             string `json:"name"`
			Arguments        string `json:"arguments"`
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"item"`
		Delta    string `json:"delta"` // *_text.delta / function_call_arguments.delta
		Response struct {
			Status            string `json:"status"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Usage *orUsage `json:"usage"`
		} `json:"response"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return StreamEvent{}, false, nil // tolerate keepalives / non-JSON
	}
	kind := event
	if kind == "" {
		kind = f.Type
	}
	switch kind {
	case "response.output_item.added":
		if f.Item.Type == "function_call" {
			return StreamEvent{Type: SEToolUseStart, ToolID: f.Item.CallID, ToolName: f.Item.Name}, true, nil
		}
	case "response.output_item.done":
		// A finished reasoning item carries the opaque payload to replay next
		// turn. The summary text arrived through the *.delta events, so only the
		// id and encrypted_content are taken here.
		if f.Item.Type == "reasoning" && (f.Item.EncryptedContent != "" || f.Item.ID != "") {
			return StreamEvent{Type: SEReasoning, ReasoningID: f.Item.ID, ReasoningEncrypted: f.Item.EncryptedContent}, true, nil
		}
	case "response.output_text.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SETextDelta, Text: f.Delta}, true, nil
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SEThinkingDelta, Text: f.Delta}, true, nil
		}
	case "response.function_call_arguments.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SEToolInputJSON, Text: f.Delta}, true, nil
		}
	case "response.completed", "response.incomplete":
		ev := StreamEvent{Type: SEMessageDelta, StopReason: "end_turn"}
		if f.Response.IncompleteDetails != nil && f.Response.IncompleteDetails.Reason == "max_output_tokens" {
			ev.StopReason = "max_tokens"
		}
		if f.Response.Usage != nil {
			ev.Usage = f.Response.Usage.norm()
		}
		return ev, true, nil
	case "response.failed", "error":
		msg := "stream error"
		if f.Error != nil {
			msg = f.Error.Message
		}
		return StreamEvent{}, false, providerError("openai-responses", msg)
	}
	return StreamEvent{}, false, nil
}

// ---- non-streaming ----

func (p *openaiResponsesProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	body, err := p.buildBody(req, false)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	resp, err := doStream(ctx, p.cfg, p.cfg.BaseURL+"/responses", body, func(r *http.Request) {
		p.setHeaders(r)
		r.Header.Set("accept", "application/json")
	}, "openai-responses")
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	return parseResponsesResponse(raw)
}

type orUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// norm maps Responses usage to the canonical Usage. InputTokens already counts
// the full input including cached tokens (OpenAI semantics); CacheReadTokens is
// the cached subset.
func (u orUsage) norm() Usage {
	return Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.InputTokensDetails.CachedTokens,
	}
}

// parseResponsesResponse decodes a non-streaming /v1/responses body into the
// neutral Message: output message text → text block, reasoning summary →
// thinking block, function_call → tool_use block (ID = call_id).
func parseResponsesResponse(raw []byte) (Message, string, Usage, error) {
	var r struct {
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
			CallID           string `json:"call_id"`
			Name             string `json:"name"`
			Arguments        string `json:"arguments"`
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *orUsage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Message{}, "", Usage{}, fmt.Errorf("openai-responses: decode response: %w (body: %s)", err, truncate(string(raw), 500))
	}
	if r.Error != nil {
		return Message{}, "", Usage{}, providerError("openai-responses", r.Error.Message)
	}
	var usage Usage
	if r.Usage != nil {
		usage = r.Usage.norm()
	}
	var blocks []ContentBlock
	hasToolCall := false
	for _, item := range r.Output {
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" && c.Text != "" {
					blocks = append(blocks, TextBlock(c.Text))
				}
			}
		case "reasoning":
			// A reasoning item carries its thinking in `summary` (summary_text parts)
			// and/or in `content` (reasoning_text parts). The streaming path already
			// accepts both — response.reasoning_summary_text.delta and
			// response.reasoning_text.delta — so read both here too; taking only
			// `summary` drops the whole turn's thinking on models that fill `content`.
			var think strings.Builder
			for _, s := range item.Summary {
				think.WriteString(s.Text)
			}
			for _, c := range item.Content {
				if c.Type == "reasoning_text" {
					think.WriteString(c.Text)
				}
			}
			// Keep the block when it has summary text OR an opaque payload to
			// replay: an encrypted-content item may carry no readable summary
			// yet still must be sent back for reasoning continuity.
			if think.Len() > 0 || item.EncryptedContent != "" || item.ID != "" {
				blocks = append(blocks, ContentBlock{
					Type:               BlockThinking,
					Thinking:           think.String(),
					ReasoningID:        item.ID,
					ReasoningEncrypted: item.EncryptedContent,
				})
			}
		case "function_call":
			args := item.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			blocks = append(blocks, ContentBlock{Type: BlockToolUse, ID: item.CallID, Name: item.Name, Input: []byte(args)})
			hasToolCall = true
		}
	}
	stop := "end_turn"
	if hasToolCall {
		stop = "tool_use"
	}
	if r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens" {
		stop = "max_tokens"
		// A call the limit cut short has arguments that do not parse; mark it
		// so the caller does not run it (see completeArguments).
		for i := range blocks {
			if blocks[i].Type != BlockToolUse {
				continue
			}
			in, truncated := completeArguments(string(blocks[i].Input), stop)
			blocks[i].Input, blocks[i].Truncated = []byte(in), truncated
		}
	}
	return Message{Role: RoleAssistant, Content: blocks}, stop, usage, nil
}

// promptCacheKey derives a stable prompt_cache_key for a Responses request.
// OpenAI uses the key as a routing hint so the successive turns of one
// conversation land on the same cache node, which raises the prefix cache hit
// rate (the vendor reports it rising markedly when the key is held constant). It
// must be stable across the turns of a session and distinct between sessions
// whose cached prefix differs.
//
// Config.PromptCacheKey, when a host sets one, is used verbatim — a real session
// id. Otherwise the key is derived from the very thing being cached: the model,
// the static system prefix, and the tool names. That prefix is constant for the
// life of a session and changes when the cached content changes, so the derived
// key tracks the cache's own identity with no host wiring. The key is only a
// routing hint — OpenAI validates the actual prefix — so a collision between two
// sessions that genuinely share a prefix is harmless, never a correctness risk.
func (c Config) promptCacheKey(req CompletionRequest) string {
	if c.PromptCacheKey != "" {
		return c.PromptCacheKey
	}
	h := sha256.New()
	io.WriteString(h, c.Model)
	h.Write([]byte{0})
	io.WriteString(h, joinSystem(req.System[:staticBoundary(req)]))
	for _, t := range req.Tools {
		h.Write([]byte{0})
		io.WriteString(h, t.Name)
	}
	return "corvid-" + hex.EncodeToString(h.Sum(nil)[:16])
}
