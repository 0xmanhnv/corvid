# Agent loop

> Package `harness` · `harness/query.go`, `harness/event.go`, `harness/streaming.go`

The loop is the heart of Corvid. Everything else — tools, permissions, compaction,
subagents — is something the loop calls into. This guide explains what one call to
`Session.Prompt` actually does.

## One turn

`harness.Query` returns an `iter.Seq2[Event, error]`. Internally it builds a `loop`
and runs `loop.run` (`harness/query.go`). One iteration of that loop is a **turn**:

1. **Proactive compaction.** If a `Compactor` is configured, `Compactor.Pre`
   conditions the history before the request (non-destructive).
2. **Stream the model turn.** `streamAndExecute` streams the completion, surfacing
   `KindThinking` / `KindText` / `KindToolUse` events, and begins executing tool
   calls as soon as each `tool_use` block finishes streaming.
3. **Append and account.** The assistant message is appended; cumulative token usage
   is surfaced as `KindUsage`.
4. **Branch on tool calls.**
   - *No tool calls* → run the continuation gates (below). If none fire, finish
     `completed`.
   - *Tool calls* → append the `tool_result` message, drain background-task
     notifications, check budgets at the turn boundary, and loop again.

```mermaid
flowchart LR
    Pre[Compactor.Pre] --> Stream[stream turn] --> Tools{tools?}
    Tools -->|yes| Exec[execute + append results] --> Budget{budget hit?}
    Budget -->|no| Pre
    Budget -->|yes| Settle[wrap-up] --> End1([max_turns / timeout])
    Tools -->|no| Gates[continuation gates] -->|continue| Stream
    Gates -->|done| End2([completed])
```

## Continuation gates

When the model stops asking for tools, the loop does **not** always stop. In order:

- **Stop hooks** (`HookRunner.Stop`) may hard-terminate (`stop_hook_prevented`) or
  force another turn by injecting blocking feedback. A guard (`stopHookActive`)
  prevents an always-blocking hook from looping forever without an intervening turn.
- **Background-task notifications** that landed are drained into the conversation; if
  any did, the loop takes another turn so the model can react.
- **Token budget.** If `TokenBudget > 0`, the agent is nudged to keep working until
  roughly 90% of the output budget or diminishing returns (`checkBudgetContinue`).
- **Final output.** If `QueryInput.FinalOutput` is set, the answer must be a JSON
  document that satisfies its schema. An invalid one is sent back as a user turn that
  names where it is wrong and which rule it breaks, up to `MaxRepairs` times; then the
  run ends `invalid_output` (see the [embedding guide](embedding.md#a-structured-final-answer)).

Only when none of these fire does the loop finish `completed`.

## Recovery paths

The loop recovers from these provider failure modes without the host doing anything:

- **Prompt too long (overflow).** On the first overflow error the loop asks the
  compactor to force one `Reactive` AutoCompact and retries the turn once
  (`hasAttemptedReactiveCompact`). If recovery is unavailable it finishes
  `prompt_too_long`.
- **`max_tokens` truncation with no tool calls.** The loop can escalate the output
  cap (if `EscalateMaxTokens` is set: to the model's declared limit,
  `ModelSettings.MaxOutputTokens`, or 64000 when that is unknown) and/or run
  resume-recovery, bounded by `maxOutputTokensRecoveryLimit = 3`, before surfacing
  the truncated turn.
- **A tool call cut off by `max_tokens`.** When a turn stops at the output limit in
  the middle of a tool call's arguments, the call is not run. Streaming, the loop
  sees the arguments end early; on a whole response (`NonStreaming`) the adapter
  marks the call `ContentBlock.Truncated`. It is answered
  with a `truncated` error result (`tool.CodeTruncated`) telling the model the call
  was cut off and to retry with a smaller one; calls that arrived whole before it run
  as usual. With `EscalateMaxTokens` set, the following turns get the raised output
  cap until one fits. This one is an ordinary tool turn and does advance `turnCount`.

The first two are *retries of the same turn* — they do not advance `turnCount`.

### A stream that breaks mid-turn

A model stream can fail after part of the turn has arrived. A tool call still being
received at that point is incomplete and is never run. Calls that had arrived whole
have already started (tools run while the stream is still arriving): the loop waits
for them, then appends the assistant turn as far as the last of those calls and their
results to the conversation and the transcript. The run still finishes `model_error`
(or `aborted_streaming` on cancellation), but a retry or a resume sees what ran
instead of repeating it. If no call had started, nothing is appended.

### Refusal

A turn that ends with the provider's `refusal` stop reason finishes the run with the
reason `refusal`, not `completed`. `Terminal.Err` carries `llm.CodeRefusal`, so
`agentcore.Run` returns an error for it. Any text that came with the refusal is kept
as the assistant message and in `Terminal.Text`; a refusal with no content appends no
assistant message at all.

## Budgets and the wrap-up phase

`MaxTurns` and `MaxDuration` are checked at the **turn boundary**, never mid-stream,
so a turn is never cut in flight. When a budget is hit, an optional **Settlement**
phase runs a short wrap-up (injecting a prompt, turning some tools off) so a
budget-terminated run can write down what it has. Calls to `DisabledTools` are
refused with an error result; their schemas stay in the request, so the wrap-up
turns still read the prompt cache. `HideDisabledTools` removes the schemas too, at
the price of sending the history uncached. The run still finishes with the
budget's reason, never `completed`. The one case that interrupts a tool mid-flight is
a tool overrunning `MaxDuration`: its `toolCtx` deadline fires, and the loop enters
wrap-up on the live parent context instead of aborting.

## Termination reasons

The last event of a run is `KindResult`, and its `Terminal` says how the run ended
(`harness/event.go`). Check two fields: `Err` is set when the run failed, and `Reason` says
why it stopped. A run that hit a limit has no error, so `Err == nil` alone does not mean
the work is finished.

| `Reason` | What happened | `Err` |
|---|---|---|
| `completed` | the model finished | nil |
| `max_turns`, `timeout` | `MaxTurns` or `MaxDuration` was reached | nil |
| `budget_exhausted` | the `Budget` allowed no further model call | nil, or the request's own |
| `stop_requested` | `StopCheck` ended the run; `Detail` says why | nil, or the request's own |
| `stop_after` | the host called `StopAfter` | nil |
| `stop_hook_prevented` | a Stop hook ended the run | nil |
| `context_exhausted` | `StopCheck` found that the conversation cannot fit any more | `context_overflow`, or the request's own |
| `invalid_output` | the answer did not satisfy `FinalOutput` after the repairs | `invalid_output` |
| `prompt_too_long` | the request was too large and compacting once did not help | the provider's error |
| `model_error` | the model call failed; without a compactor this includes a request that is too large | the provider's error |
| `refusal` | the model declined to continue | `refusal` |
| `aborted_streaming`, `aborted_tools` | the context was cancelled, while the model wrote or while tools ran | the context's error |
| `consumer_stopped` | the host stopped ranging. There is no `KindResult`; only `QueryInput.OnExit` sees it | nil |

`blocking_limit`, `image_error` and `hook_stopped` are declared too, but the loop does not
end a run with them today.

`Terminal` also has:

- `StopReason`: what the provider gave for the last model turn. `max_tokens` means the
  text was cut off.
- `Text`: the assistant's final text. With `FinalOutput`, `Output` is the checked document.
- `Usage` for this one `Prompt`, and `SubagentUsage` for its subagents, kept separate.
  `Session.Usage()` is the total for the session, including what a resumed transcript had
  recorded; `Session.LastUsage()` is the last prompt alone.
- `Turns`, and `Messages`, the whole conversation.

## Ending a run from the host

`QueryInput.StopCheck` is called before every model call, after compaction has had
its turn. It sees a `RunState` (turn number, messages, the last reported request
size, usage so far, and what finished subagents have spent) and can return a `StopRequest` to end the run there:

```go
in.StopCheck = func(ctx context.Context, st harness.RunState) *harness.StopRequest {
    // compactor is the *compaction.Compactor the run uses.
    if f := compactor.Fit(st.Messages); !f.Fits {
        return &harness.StopRequest{
            Reason: harness.ReasonContextExhausted,
            Detail: fmt.Sprintf("prefix %d + kept tail %d exceed the window %d", f.Prefix, f.Tail, f.Window),
        }
    }
    return nil
}
```

`compaction.Compactor.Fit` measures what no compaction can shrink, the system prompt
and tools plus the most recent turn, against the window.

The run ends with that reason and `Terminal.Detail`. `context_exhausted` also gets
an error carrying `llm.CodeContextOverflow` unless the request names its own; a
request with no reason ends as `stop_requested`. Use it when you know the run cannot
go on (compacting again would free nothing, a spending limit is reached) instead of
waiting for the provider to reject a request.

## A hard spending limit

`QueryInput.Budget` (`Options.Budget` on a `Session`) is a limit the run shares with
every subagent it starts: a child started from a tool call charges the same `Budget`
(it travels in `harness.ParentRun`; `subagent.Config.Budget` sets it for a run with no
parent, such as the coordinator's). The loop reports what each model response cost
(`Spend`), before any tool call of that response starts, and asks before every model
call whether another may be made (`Exhausted`). A non-nil answer ends the run with
`budget_exhausted` (or the request's own reason) and no wrap-up phase. Fanning work
out to subagents therefore cannot overrun it. `harness.NewBudget` adds the usage up
and leaves the measure to the host, so a cost cap uses the host's own price table:

```go
budget := harness.NewBudget(func(total llm.Usage) *harness.StopRequest {
    if priceUSD(total) >= 2.00 {
        return &harness.StopRequest{Detail: "cost cap of $2.00 reached"}
    }
    return nil
})
```

A response's usage is known only when the provider reports it, so the limit can be
passed by at most the one response in flight.

## Output cap

`QueryInput.MaxTokens` is the output cap of each request. Left at 0 it is the model's
declared output limit, `ModelSettings.MaxOutputTokens`; when that is 0 too, the loop
sends no cap and the adapter applies its own default (8192 on the Anthropic format,
nothing on the OpenAI format). An explicit `MaxTokens` above the declared limit is
lowered to it.

## Streaming vs non-streaming

By default each turn is a token stream. `QueryInput.NonStreaming` (exposed as
`Options.NonStreaming`) runs each model call as a single request via
`Provider.Complete`; the host receives the same event sequence, just delivered when
the full response arrives.

## Testing seam

`QueryDeps` injects the side-effect boundaries — `CallModel`, `CallModelSync`,
`NewID` — so the entire loop can be driven by a scripted provider with no network.
This is how the harness tests exercise tool execution, message threading, permission
denial, max-turns, and parallel reads end to end. To test an agent of your own, use the
scripted provider in `corvidtest`: see the [testing guide](testing.md).
