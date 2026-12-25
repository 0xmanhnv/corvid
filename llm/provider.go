package llm

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// StreamEventType enumerates the normalized streaming events every adapter
// emits, regardless of wire format.
type StreamEventType string

const (
	SEMessageStart      StreamEventType = "message_start"
	SETextDelta         StreamEventType = "text_delta"
	SEThinkingDelta     StreamEventType = "thinking_delta"
	SEThinkingSignature StreamEventType = "thinking_signature"
	SEToolUseStart      StreamEventType = "tool_use_start"
	SEToolInputJSON     StreamEventType = "tool_input_delta"
	// SEToolUseSignature carries Gemini's thought_signature for the current
	// tool_use block (see ContentBlock.ThoughtSignature). Mirrors
	// SEThinkingSignature's role for thinking blocks; emitted only by the
	// OpenAI adapter against Gemini's compatibility endpoint.
	SEToolUseSignature StreamEventType = "tool_use_signature"
	SEMessageDelta     StreamEventType = "message_delta" // carries stop_reason / usage
	SEMessageStop      StreamEventType = "message_stop"
	// SERedactedThinking carries one whole redacted_thinking block; Text is its
	// opaque data. The accumulator keeps it as a BlockRedactedThinking block.
	SERedactedThinking StreamEventType = "redacted_thinking"
	// SEReasoning carries a finished OpenAI Responses reasoning item (its id and
	// opaque encrypted_content) so it can be replayed next turn. The accumulator
	// attaches it to the thinking block in flight. Emitted only by the Responses
	// adapter; ReasoningID / ReasoningEncrypted on the event carry the payload.
	SEReasoning StreamEventType = "reasoning"
)

// StreamEvent is one normalized model-level streaming event (FR-03.5).
type StreamEvent struct {
	Type       StreamEventType
	Text       string // text/thinking/tool_input JSON fragment
	ToolID     string // tool_use_start
	ToolName   string // tool_use_start
	StopReason string // message_delta
	// ToolIndex is the provider-assigned tool_calls[] index, carried on
	// SEToolUseStart and SEToolUseSignature so a signature can be matched to the
	// call it belongs to rather than to whichever call started last. Only the
	// OpenAI Chat Completions adapter populates it (that wire format indexes
	// parallel calls); elsewhere it is 0 and consumers fall back to the most
	// recently started call.
	ToolIndex int
	// ReasoningID and ReasoningEncrypted carry an OpenAI Responses reasoning
	// item on an SEReasoning event (its id and opaque encrypted_content). The
	// accumulator attaches them to the thinking block in flight so they persist
	// on the assembled ContentBlock for replay. Empty on every other event.
	ReasoningID        string
	ReasoningEncrypted string
	// Usage arrives on message_start and message_delta. For FormatAnthropic the
	// two ECHO the input side (input_tokens, cache read/creation) rather than
	// partitioning it, so folding them with Usage.Add double-counts those
	// fields. Use Usage.MergeEcho, which maxes the echoed input fields and
	// accumulates output — see Accumulator.Add.
	Usage Usage
}

// Format selects the wire protocol of a Provider.
type Format string

const (
	FormatAnthropic Format = "anthropic"
	FormatOpenAI    Format = "openai"
	// FormatOpenAIResponses speaks the OpenAI Responses API (POST /v1/responses),
	// distinct from FormatOpenAI's Chat Completions (/chat/completions).
	FormatOpenAIResponses Format = "openai-responses"
)

// MaxTokensFieldCompletion is the Config.MaxTokensField value that moves the
// OpenAI Chat Completions output cap onto "max_completion_tokens". Any other
// value keeps the classic "max_tokens".
const MaxTokensFieldCompletion = "max_completion_tokens"

// Config configures the built-in providers (FR-03.4).
type Config struct {
	Format     Format
	BaseURL    string
	APIKey     string
	Model      string
	APIVersion string // Anthropic only; default 2023-06-01
	HTTPClient *http.Client
	// Proxy, when set, routes all model requests through the given proxy URL —
	// "http://", "https://" or "socks5://" (optionally with user:pass@). It only
	// affects the built-in client: when empty, the built-in client falls back to
	// the standard HTTP_PROXY / HTTPS_PROXY / NO_PROXY environment variables.
	// Ignored when the caller supplies its own HTTPClient.
	Proxy string
	// MaxRetries bounds transient-failure retries on the model request
	// establishment: a connection error or reset before the response starts, a
	// timeout, or a 408 / 429 / 500 / 502 / 503 / 504 / 529 status. 0 = default
	// 5; negative disables retrying. Only this phase is retried: once a
	// response has started, nothing is sent again, so output the consumer has
	// already seen is never replayed. A mid-stream drop is surfaced as an error.
	MaxRetries int
	// RetryInterval, when > 0, replaces the exponential backoff between
	// establishment retries with this FIXED wait. 0 (default) keeps the
	// 0.5s/1s/2s… ladder, each wait drawn at random from the upper half of its
	// step so that clients which failed together do not retry together. A host
	// that wants a predictable, operator-set cadence sets both MaxRetries and
	// this. A server's Retry-After still wins when it asks for longer.
	RetryInterval time.Duration
	// RetryMaxDelay caps any single wait between retries, including one a
	// server asked for with Retry-After. 0 = default one minute.
	RetryMaxDelay time.Duration
	// StreamIdleTimeout, when > 0, fails a response whose body goes silent for
	// this long: no bytes at all, not even a keep-alive. Without it a stream
	// that stalls (a dead connection the network never reports) hangs the run
	// until its context ends. The failure is CodeUnavailable and is not
	// retried, since part of the response may already have been delivered.
	// Size it above the longest pause the model makes between events — providers
	// send keep-alives every few seconds, so a minute or two is safe.
	StreamIdleTimeout time.Duration
	// EmptyResponseRetries bounds how many times a completed-but-EMPTY response
	// is re-requested (FormatOpenAI only; see emptyResponseRetries). 0 = default
	// 2; negative disables. Separate from MaxRetries because an empty-response
	// retry re-sends the whole prompt rather than re-establishing a request.
	EmptyResponseRetries int
	// EmptyResponseInterval, when > 0, replaces the exponential backoff before
	// each empty-response retry with this FIXED wait. 0 keeps the ladder.
	EmptyResponseInterval time.Duration
	// RateLimit, when set, bounds the request rate shared across every caller of
	// the built Provider (per-second and/or per-minute). Retries do not count.
	RateLimit *RateLimit

	// ThinkingType toggles extended/reasoning mode via the request's
	// "thinking":{"type":...} field, for both formats. "" omits it (provider
	// default); any other value ("enabled", "disabled", "adaptive") is sent
	// verbatim. Setting it also tells the adapters this endpoint takes the
	// field: with it empty, a per-request "disabled" is not sent at all.
	ThinkingType string
	// ReasoningEffort sets the reasoning strength. "" omits it. For OpenAI it maps
	// to "reasoning_effort"; for Anthropic to "output_config":{"effort":...}.
	// Typical values: low / medium / high / max.
	ReasoningEffort string
	// ThinkingPrefixOptOut sends Anthropic's opt-out for the preserved-thinking
	// prefix check ("prefix_mismatch_behavior":"drop_block" plus the
	// anthropic-beta: thinking-binding-controls-2026-08-01 header) so the API
	// drops a stale replayed thinking block instead of answering 400 when the
	// content before it changed. corvid edits history on almost every turn, so a
	// thinking-replaying session would otherwise trip that check (there is also a
	// server-agnostic fallback that re-sends once with thinking stripped).
	//
	// Off by default and auto-on only for the real api.anthropic.com endpoint,
	// where the beta is known: an arbitrary proxy or OpenAI-compatible gateway may
	// reject an unknown beta, so set this true only for a gateway that accepts it.
	// Anthropic format only.
	ThinkingPrefixOptOut bool
	// MaxTokensField selects which request key carries the output cap on
	// FormatOpenAI (Chat Completions). "" (default) sends the classic
	// "max_tokens"; MaxTokensFieldCompletion sends "max_completion_tokens"
	// instead. OpenAI's reasoning models reject "max_tokens" outright
	// (unsupported_parameter) and accept only the newer key, whose budget covers
	// reasoning tokens plus visible output; most OpenAI-compatible gateways still
	// take the old one, hence the opt-in default. Exactly one key is ever sent.
	// Ignored by the Anthropic and Responses formats, which name the field
	// themselves ("max_tokens" / "max_output_tokens").
	MaxTokensField string
	// CacheControl makes FormatOpenAI send prompt-cache markers: the system
	// prompt and the marked messages go out with "content" as an array of text
	// parts, the last of which carries "cache_control":{"type":"ephemeral"}
	// (plus "ttl" when the request names one), at the same boundaries the
	// Anthropic format uses. Turn it on for a gateway that serves a caching
	// model (Claude, and others that take explicit breakpoints) through Chat
	// Completions and reads the marker from content parts.
	//
	// Off by default: OpenAI's own endpoint caches automatically and takes no
	// marker, and a strict OpenAI-compatible endpoint rejects the unknown
	// field. Cache usage is read from the response either way. Ignored by the
	// other formats (FormatAnthropic always marks, unless a request sets
	// DisableCache).
	CacheControl bool

	// PromptCacheKey, when set, is sent verbatim as the Responses request's
	// prompt_cache_key (FormatOpenAIResponses only) — a host's real session id.
	// Left empty, a stable key is derived from the cached prefix (model, static
	// system prompt, tool names) so successive turns share a cache node without
	// any host wiring. See Config.promptCacheKey. Gated by DisableCache; ignored
	// by the Anthropic and Chat Completions formats.
	PromptCacheKey string
	// DisableResponsesReasoning turns OFF cross-turn reasoning continuity on
	// FormatOpenAIResponses: the adapter then neither asks the API for the opaque
	// reasoning (include=reasoning.encrypted_content) nor replays reasoning items
	// on later turns — the pre-reasoning behaviour, byte-for-byte. Default (false)
	// keeps continuity on, which improves accuracy and cache hits on OpenAI
	// reasoning models. Set it for a Responses-compatible endpoint that rejects
	// the include field. Ignored by the other formats.
	DisableResponsesReasoning bool

	limiter *rateLimiter // built from RateLimit by NewProvider; shared via the provider
}

// defaultMaxRetries is the establishment retry count of an unset Config. With
// the default ladder it rides out about a quarter of a minute of 429s or
// overload before giving up; the previous three gave up after 3.5 s.
const defaultMaxRetries = 5

// retries returns the effective retry count (0 → default; negative → 0).
func (c Config) retries() int {
	if c.MaxRetries == 0 {
		return defaultMaxRetries
	}
	if c.MaxRetries < 0 {
		return 0
	}
	return c.MaxRetries
}

// retryDelay is the longest wait before establishment retry number attempt
// (0-based) when the server names none: the configured fixed interval when
// set, the exponential ladder otherwise, capped at maxRetryDelay.
func (c Config) retryDelay(attempt int) time.Duration {
	if c.RetryInterval > 0 {
		return min(c.RetryInterval, c.maxRetryDelay())
	}
	return min(expBackoff(attempt), c.maxRetryDelay())
}

// maxRetryDelay is the cap on a single wait (0 → one minute).
func (c Config) maxRetryDelay() time.Duration {
	if c.RetryMaxDelay > 0 {
		return c.RetryMaxDelay
	}
	return time.Minute
}

// emptyRetries returns the effective empty-response retry count
// (0 → default emptyResponseRetries; negative → 0).
func (c Config) emptyRetries() int {
	if c.EmptyResponseRetries == 0 {
		return emptyResponseRetries
	}
	if c.EmptyResponseRetries < 0 {
		return 0
	}
	return c.EmptyResponseRetries
}

// emptyRetryDelay is the wait before empty-response retry number attempt.
func (c Config) emptyRetryDelay(attempt int) time.Duration {
	if c.EmptyResponseInterval > 0 {
		return c.EmptyResponseInterval
	}
	return min(expBackoff(attempt), c.maxRetryDelay())
}

// Provider produces a completion, either streamed (Stream) or in a single
// non-streaming round-trip (Complete). Hosts may implement this interface to
// plug in private RPC backends (FR-03.7). Stream's iterator yields normalized
// events; a terminal error is delivered as (zero, err) and ends iteration.
// Complete performs a real non-streaming request (the wire carries
// stream:false and the whole JSON body is parsed at once) and returns the fully
// assembled assistant message, the provider stop reason, and cumulative usage.
type Provider interface {
	Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error]
	Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error)
}

// NewProvider builds a built-in provider for cfg.Format. Missing APIKey/BaseURL
// fall back to standard environment variables and public endpoints.
func NewProvider(cfg Config) (Provider, error) {
	if cfg.HTTPClient == nil {
		client, err := defaultHTTPClient(cfg.Proxy)
		if err != nil {
			return nil, err
		}
		cfg.HTTPClient = client
	}
	if cfg.RateLimit != nil {
		cfg.limiter = newRateLimiter(*cfg.RateLimit) // shared by the provider (cfg copies the pointer)
	}
	switch cfg.Format {
	case FormatAnthropic:
		if cfg.APIKey == "" {
			cfg.APIKey = os.Getenv("ANTHROPIC_API_KEY")
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = envOr("ANTHROPIC_BASE_URL", "https://api.anthropic.com")
		}
		if cfg.APIVersion == "" {
			cfg.APIVersion = "2023-06-01"
		}
		return &anthropicProvider{cfg: cfg}, nil
	case FormatOpenAI:
		if cfg.APIKey == "" {
			cfg.APIKey = os.Getenv("OPENAI_API_KEY")
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = envOr("OPENAI_BASE_URL", "https://api.openai.com/v1")
		}
		return &openaiProvider{cfg: cfg}, nil
	case FormatOpenAIResponses:
		if cfg.APIKey == "" {
			cfg.APIKey = os.Getenv("OPENAI_API_KEY")
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = envOr("OPENAI_BASE_URL", "https://api.openai.com/v1")
		}
		return &openaiResponsesProvider{cfg: cfg}, nil
	default:
		return nil, NewError(CodeInvalidConfig, fmt.Sprintf("llm: unknown format %q (use anthropic, openai or openai-responses)", cfg.Format))
	}
}

// defaultHTTPClient builds the built-in HTTP client. A non-empty proxy
// ("http://", "https://" or "socks5://") routes every request through it;
// an empty proxy falls back to the standard *_PROXY environment variables
// (net/http's ProxyFromEnvironment). The transport is cloned from
// http.DefaultTransport so it keeps the standard timeouts and connection pool.
func defaultHTTPClient(proxy string) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if proxy == "" {
		tr.Proxy = http.ProxyFromEnvironment
		return &http.Client{Transport: tr}, nil
	}
	u, err := url.Parse(proxy)
	if err != nil {
		return nil, WrapError(CodeInvalidConfig, fmt.Sprintf("llm: invalid proxy %q", proxy), err)
	}
	switch u.Scheme {
	case "http", "https", "socks5": // supported by net/http's Transport.Proxy
	case "":
		return nil, NewError(CodeInvalidConfig, fmt.Sprintf("llm: proxy %q missing scheme (use http://, https:// or socks5://)", proxy))
	default:
		return nil, NewError(CodeInvalidConfig, fmt.Sprintf("llm: unsupported proxy scheme %q (use http, https or socks5)", u.Scheme))
	}
	tr.Proxy = http.ProxyURL(u)
	return &http.Client{Transport: tr}, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// joinSystem renders the system segments into a single string.
func joinSystem(segs []string) string {
	parts := make([]string, 0, len(segs))
	for _, s := range segs {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// effort is the reasoning effort a request is sent with: its own override,
// else the configured one.
func (c Config) effort(req CompletionRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return c.ReasoningEffort
}

// thinkingPrefixOptOut reports whether to send the preserved-thinking opt-out
// (field + beta header). On when ThinkingPrefixOptOut is set, else auto-on only
// for the real Anthropic endpoint, where the beta is known. An unparsable or
// third-party BaseURL gets nothing: the opt-out must never reach a proxy that
// might reject the unknown beta.
func (c Config) thinkingPrefixOptOut() bool {
	if c.ThinkingPrefixOptOut {
		return true
	}
	u, err := url.Parse(c.BaseURL)
	return err == nil && u.Host == "api.anthropic.com"
}
