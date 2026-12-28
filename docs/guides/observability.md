# Observability

> Packages `harness`, `otel` · `harness/event.go`, `harness/trace.go`, `otel/otel.go`

Corvid prints nothing and logs nothing. You get everything through these four:

| You want | Use |
|---|---|
| to show progress to a user | the events of `Session.Prompt` |
| to keep an audit record of tool calls | `Options.OnToolResult` |
| timings in your tracing system | `Options.Tracer` |
| to learn about settings that were ignored | `Options.OnWarn` |

## Events

| `ev.Kind` | Field | When |
|---|---|---|
| `KindThinking`, `KindText` | `ev.Text` | a piece of text arrived |
| `KindToolUse` | `ev.ToolUse` (`Name`, `ID`, `Input`) | the model asked for a tool |
| `KindProgress` | `ev.Text` | a running tool reports progress |
| `KindToolResult` | `ev.ToolResult` (`ToolUseID`, `Content`, `IsError`) | a tool finished or was refused |
| `KindUsage` | `ev.Usage` | after each model call; the total of this run so far |
| `KindResult` | `ev.Terminal` | once, at the end |

Text comes in pieces; join them or print them as they arrive. If you stop ranging before
the end, there is no `KindResult`.

`ev.Terminal` is the summary: `Reason`, `Err`, `Text`, `Turns`, `Usage`, `SubagentUsage`
and more. [Termination reasons](agent-loop.md#termination-reasons) explains `Reason`.

## Usage and cost

```go
u := session.Usage() // the whole session
fmt.Printf("in %d (from cache %d), out %d\n", u.InputTokens, u.CacheReadTokens, u.OutputTokens)
```

`InputTokens` is all input; the cache figures are parts of it. Tokens used by subagents are
counted apart, in `Terminal.SubagentUsage`, and are not in `Usage`: add both for the cost of
a run. Corvid knows no prices. To act on the numbers while a run is going, use a
[budget](agent-loop.md#a-hard-spending-limit).

## Every tool call

```go
opts.OnToolResult = func(ctx context.Context, id, name string, input json.RawMessage, res tool.Result) {
	slog.InfoContext(ctx, "tool", "id", id, "name", name, "error", res.IsError, "code", res.ErrorCode)
}
```

It gets the input as it was finally used, and the full result, including the typed value in
`res.Data` that the model never sees. It is called for tools that ran; a call that was
denied or blocked appears only as a `KindToolResult` event with an error. It must be safe
for concurrent use. Inputs and results can hold secrets: decide what you log.

## Traces

`Options.Tracer` gets one span for each model call and each tool call:

| Span | At the start | At the end |
|---|---|---|
| `model.call` | `messages`, `tools`, `streaming` | `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens`, `stop_reason` |
| `tool.call` | `tool`, `tool_use_id` | `is_error` |

The attributes are counts and identifiers, never the text of a prompt or a result. An error
is passed to the tracer as it is, and its message can quote a provider or a tool.

For OpenTelemetry there is a ready adapter. It is a module of its own, so the core does not
depend on OpenTelemetry:

```bash
go get github.com/0xmanhnv/corvid/otel@main
```

```go
opts.Tracer = otel.New(tracerProvider) // your trace.TracerProvider
```

Pass a real provider: `otel.New(nil)` records nothing. Token counts and tool names use the
OpenTelemetry names for generative AI (`gen_ai.usage.input_tokens`, `gen_ai.tool.name`).

For another system, implement `harness.Tracer`. It has one method, which starts a span and
returns the function that ends it:

```go
type logTracer struct{}

func (logTracer) Start(ctx context.Context, name string, attrs map[string]any) (context.Context, func(error, map[string]any)) {
	start := time.Now()
	return ctx, func(err error, end map[string]any) {
		slog.InfoContext(ctx, name, "took", time.Since(start), "start", attrs, "end", end, "err", err)
	}
}
```

Subagents started by a tool call use the same tracer, and a span started from the `ctx` of
the surrounding one becomes its child.
