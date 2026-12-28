# Hooks

> Package `hook` · `hook/hook.go`

A hook is a Go function that Corvid calls at a fixed point of a run. It can watch, and at
some points it can block, change or add something.

```go
hooks := hook.NewRegistry()
hooks.On(hook.PreToolUse, func(ctx context.Context, ev hook.Event) hook.Result {
	if ev.ToolName == tool.BashName && bytes.Contains(ev.Input, []byte("terraform apply")) {
		return hook.Result{Decision: "block", Message: "Use `terraform plan`. A person applies it."}
	}
	return hook.Result{}
})
opts.Hooks = hooks
```

The model reads `Message` as the result of its call, so say what to do instead.

## The ten points

| Point | When | Set in `hook.Event` | What the result can do |
|---|---|---|---|
| `SessionStart` | the first prompt of an empty conversation | | nothing |
| `UserPromptSubmit` | every prompt, before it is sent | `Prompt` | `AdditionalContext` is added to the prompt |
| `PreToolUse` | a call was allowed and is about to run | `ToolName`, `Input` | block it, or replace its input with `UpdatedInput` |
| `PostToolUse` | a call has run | `ToolName`, `Input`, `Result`, `IsError` | nothing |
| `PostToolUseFailure` | the same, only for a failed call; it comes after `PostToolUse` | as above | nothing |
| `PreCompact` | history was summarized and the summary is about to be used | `Messages` | `AdditionalContext` is carried into the shorter conversation |
| `PostCompact` | after that | `Messages`, `PriorMessages` | nothing |
| `SubagentStart` | a subagent starts | `AgentType` | nothing |
| `Stop` | the model wants to end its turn | `Messages` | block to make it go on, or `PreventContinuation` to end the run |
| `SessionEnd` | never by itself: call `hooks.FireSessionEnd(ctx)` when you are done | | nothing |

`SubagentStart` and the tool hooks of subagents need the registry in
`subagent.Config.Hooks` as well.

## Blocking

`Decision: "block"` stops the action; `""` and `"approve"` let it go on. Any other text
blocks too, so a typing mistake does not open a door
([`Policy.HookDecisions`](permissions.md#strict-and-compatible-permissionpolicy) can change
that). `Decision` has an effect in `PreToolUse` and `Stop` only.

With several hooks on one point, they run in the order you added them. In `PreToolUse` the
first block wins, and if several replace the input, the last one wins.

A hook runs **after** the permission check. It can refuse a call that was allowed; it
cannot allow one that was denied. If your `CanUseTool` asks a person, they are asked first,
and the hook may still refuse. For something that must never run, a
[deny rule](permissions.md#rule-matching) is simpler and comes before the question.

## Changing the input

```go
hooks.On(hook.PreToolUse, func(ctx context.Context, ev hook.Event) hook.Result {
	if ev.ToolName != "search_orders" {
		return hook.Result{}
	}
	var in map[string]any
	if err := json.Unmarshal(ev.Input, &in); err != nil {
		return hook.Result{Decision: "block", Message: err.Error()}
	}
	in["tenant"] = tenant // the model does not choose this
	out, err := json.Marshal(in)
	if err != nil {
		return hook.Result{Decision: "block", Message: err.Error()}
	}
	return hook.Result{UpdatedInput: out}
})
```

The new input is checked against the schema and the permission rules again.

## Keeping the agent at work

A `Stop` hook can send the model back when something is missing:

```go
hooks.On(hook.Stop, func(ctx context.Context, ev hook.Event) hook.Result {
	if err := exec.CommandContext(ctx, "go", "test", "./...").Run(); err != nil {
		return hook.Result{Decision: "block", Message: "The tests fail. Fix them before you finish."}
	}
	return hook.Result{}
})
```

After a block, the hook is not asked again until the model has used a tool, so it cannot
trap a run in a loop. That also means a model that answers with text alone gets through
the second time. `PreventContinuation: true` ends the run with the reason
`stop_hook_prevented`, and `Message` becomes `Terminal.Text`.

If you only need the answer to have a certain shape, use
[`FinalOutput`](embedding.md#a-structured-final-answer).

## Things to know

- A hook runs inside the loop: while it works, that part of the run waits. Tools can run in
  parallel, so a hook must be safe to call from several goroutines.
- In the default policy hooks see a [deferred tool](tools.md#deferred-tools) as
  `ExecuteExtraTool`. Set `Policy.DeferredHooks` to `permission.DeferredHooksOwnName` to
  see it under its own name too.
- To change what the model reads from a tool, use `Options.RewriteToolResult`; hooks after
  a call only watch.
- `Options.Hooks` accepts any `harness.HookRunner`. The registry is the ready-made one.
