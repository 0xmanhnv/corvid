# Models

> Package `llm` · `llm/provider.go`, `llm/errors.go`

Corvid talks to a model through one interface, `llm.Provider`, and has one message model
for all of them. Changing the model is a change of configuration, not of code.

## Connect a model

```go
provider, err := llm.NewProvider(llm.Config{
	Format: llm.FormatAnthropic,
	Model:  "your-model",
})
```

`Format` is the wire format the endpoint speaks, not the vendor:

| `Format` | API | Key and address when `Config` leaves them empty |
|---|---|---|
| `llm.FormatAnthropic` | Anthropic Messages | `ANTHROPIC_API_KEY`, `ANTHROPIC_BASE_URL` |
| `llm.FormatOpenAI` | OpenAI Chat Completions, which most gateways and local servers offer | `OPENAI_API_KEY`, `OPENAI_BASE_URL` |
| `llm.FormatOpenAIResponses` | OpenAI Responses | `OPENAI_API_KEY`, `OPENAI_BASE_URL` |

For your own server or a gateway, set `BaseURL`:

```go
provider, err := llm.NewProvider(llm.Config{
	Format:  llm.FormatOpenAI,
	BaseURL: "http://localhost:8000/v1",
	APIKey:  "unused",
	Model:   "my-local-model",
})
```

`NewProvider` does not contact the endpoint and does not complain about a missing key. A
wrong key or model name shows up in the first run, in `Terminal.Err`.

One provider can serve many sessions at once, and sessions that share a provider share its
rate limit. `Proxy` routes the requests through a proxy; without it the usual `HTTP_PROXY`
and `HTTPS_PROXY` variables apply.

## Retries and rate limits

A request that fails before the response starts is sent again: a connection error, a
timeout, or status 408, 429, 500, 502, 503, 504 or 529. Once a response has started,
nothing is repeated, so your user never sees the same text twice.

| `llm.Config` field | Default | Meaning |
|---|---|---|
| `MaxRetries` | 5 | how many times to try again; negative means never |
| `RetryInterval` | growing: 0.5 s, 1 s, 2 s, ... | a fixed wait instead |
| `RetryMaxDelay` | 1 minute | the longest single wait, also when the server asks for more |
| `StreamIdleTimeout` | off | fail a response that sends no bytes for this long |
| `EmptyResponseRetries` | 2 | ask again when a response is complete but empty (Chat Completions only) |
| `RateLimit` | none | requests per second and per minute, for everyone who shares the provider |

`StreamIdleTimeout` is worth setting in a service. Without it a dead connection can hold a
run until its context ends. One or two minutes is safe.

```go
provider, err := llm.NewProvider(llm.Config{
	Format:            llm.FormatAnthropic,
	Model:             model,
	StreamIdleTimeout: 2 * time.Minute,
	RateLimit:         &llm.RateLimit{PerMinute: 60},
})
```

More on a busy provider: [prompt caching](prompt-caching.md#when-the-provider-is-busy).

## Thinking and output size

Set these once per session, in `Options.ModelSettings`:

```go
opts.ModelSettings = llm.ModelSettings{
	Thinking:        "adaptive", // or "enabled", "disabled"
	ReasoningEffort: "medium",
	MaxOutputTokens: 32_000, // the most your model can write in one response
}
```

The values are sent as they are, so use what your endpoint accepts. Changing them in the
middle of a conversation makes the provider read all of it again without its cache. The
same two fields exist in `llm.Config` (`ThinkingType`, `ReasoningEffort`) as the default
for every session of that provider.

`Options.MaxTokens` limits one response. When it is 0, `MaxOutputTokens` is used; when
that is 0 too, the Anthropic format asks for 8192 and the OpenAI formats send no limit.
OpenAI's reasoning models want the limit in another field: set
`MaxTokensField: llm.MaxTokensFieldCompletion` in `llm.Config`.

## Errors

Every failure from this package carries a code that does not change between vendors:

```go
switch llm.CodeOf(err) {
case llm.CodeAuth:
	return errors.New("check the API key")
case llm.CodeRateLimited, llm.CodeUnavailable:
	return retryLater(err)
}
```

| Code | Meaning |
|---|---|
| `auth` | the provider refused the credentials |
| `rate_limited` | too many requests or tokens |
| `unavailable` | network failure, timeout, overload or a server error |
| `context_overflow` | the request does not fit the model's window |
| `invalid_request` | the provider rejected the request for another reason |
| `refusal` | the model declined to continue |
| `unsupported_content` | an image or a document sent to a format that cannot carry it |
| `invalid_config`, `invalid_argument` | a mistake in how Corvid was called |
| `unknown` | anything else |

In a run these arrive in `Terminal.Err`, see
[the agent loop](agent-loop.md#termination-reasons). `llm.IsCode(err, code)` tests for one.
Failed tool calls have codes of their own (`tool.CodePermissionDenied` and others in
`tool/tool.go`), on the result's `ToolError`.

## Images and documents

`llm.ImageBlock(mediaType, base64)` and `llm.DocumentBlock(mediaType, base64)` make content
blocks. `Session.Prompt` takes text, so a block reaches the model through a tool that
returns it in `tool.Result.Content`. Only the Anthropic format can carry them:
`llm.SupportsVision(format)` tells you, and the other formats answer with
`unsupported_content` rather than dropping the picture.

## Your own provider

Anything that implements `llm.Provider` can be `Options.Provider`:

- `Stream` returns the response as a sequence of `llm.StreamEvent`.
- `Complete` returns it in one piece. It is used when `Options.NonStreaming` is set.

Return errors made with `llm.NewError` or `llm.WrapError` so that `CodeOf` works. The
overflow code matters most: compaction reacts to `llm.CodeContextOverflow`. The adapters
in `llm/` and the scripted provider in `corvidtest/` are examples to read.
