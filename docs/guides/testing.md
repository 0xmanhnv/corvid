# Testing

> Package `corvidtest` · `corvidtest/corvidtest.go`

Test your agent without a model: no network, no key, the same result every time.
`corvidtest.Provider` plays a script in place of the model. Everything else is real: the
loop, your tools, permissions, hooks and the transcript.

```go
model := corvidtest.NewProvider(
	corvidtest.ToolTurn("call1", "order_status", `{"order_id":"1042"}`),
	corvidtest.TextTurn("It has shipped."),
)
answer, err := agentcore.Run(ctx, agentcore.Options{
	Provider: model,
	Tools:    []tool.CoreTool{orderStatus},
}, "Where is order 1042?")
```

Each entry of the script answers one model call, in order. Here the first call asks for a
tool, Corvid runs it, and the second call gives the answer.

| Make a turn with | The model |
|---|---|
| `corvidtest.TextTurn(text)` | says something and stops |
| `corvidtest.ToolTurn(id, name, inputJSON)` | calls one tool |
| `corvidtest.Turn{...}` | does anything else: several tool calls, thinking, a stop reason, token usage |

A run that needs more turns than the script has fails with an error that says so.

## What to test

A script says what the model does, so these tests cannot tell you whether a model will
choose well. They tell you that your side is right when it does or does not.

**What was sent to the model.** `Requests()` has every request, with the system prompt,
the tools and the messages:

```go
last := model.Requests()[model.Calls()-1]
if len(last.Tools) != 1 {
	t.Errorf("the model was offered %d tools, want 1", len(last.Tools))
}
```

**That a dangerous call is refused.** Script the call and check that nothing happened.
[Get started](../getting-started.md#6-test-it-without-a-model) has this one in full.

**That limits hold.** Script more tool turns than `MaxTurns` allows and check
`Terminal.Reason`.

**That your program survives a failure.** `FailCall` makes the n-th call fail:

```go
model := corvidtest.NewProvider(corvidtest.TextTurn("hello again")).
	FailCall(1, llm.NewError(llm.CodeUnavailable, "the provider is down"))
```

The first prompt ends with that error in `Terminal.Err`. A failed call uses up no turn, so
the next prompt gets "hello again". There are no retries here: they belong to the real
providers, below this level.

## Testing a tool alone

A tool is a value with a `Call` method:

```go
res, err := orderStatus.Call(ctx, json.RawMessage(`{"order_id":"1042"}`), &tool.ToolContext{})
```

This skips the schema check, permissions and hooks, which belong to the loop.

## With a real model

For the question "does the model choose well?" you need the model. Keep such tests apart,
for example behind an environment variable, run each case several times, and check what the
agent did (the tool calls, the state afterwards) rather than its words.
