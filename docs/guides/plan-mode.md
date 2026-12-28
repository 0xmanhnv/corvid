# Plan mode

> Package `plan` · `plan/plan.go`

In plan mode the agent can look but not touch. It explores, writes a plan and presents it.
When you approve, it gets permission to do the work, in the same conversation.

```go
opts.Plan = &agentcore.PlanOptions{
	StartInPlanMode: true,
	Approver: func(ctx context.Context, plan string) (bool, string) {
		fmt.Println(plan)
		fmt.Print("Go ahead? [y/N] ")
		var answer string
		fmt.Scanln(&answer)
		return answer == "y", "Keep the change smaller."
	},
}
```

The second value is feedback. It is used only when you do not approve.

**Set `Approver`.** Without one, every plan is approved at once.

## How it goes

```mermaid
flowchart LR
    Explore["Read only:<br/>explore, write a plan"] -->|ExitPlanMode| Ask{"Approver"}
    Ask -->|"no, with feedback"| Explore
    Ask -->|yes| Work["TargetMode:<br/>do the work"]
    Work -->|EnterPlanMode| Explore
```

Setting `Options.Plan` gives the model two tools:

- `ExitPlanMode` carries the plan. It calls your `Approver` and, on approval, changes the
  permission mode for the rest of the run and for later prompts.
- `EnterPlanMode` lets the model go back to planning by itself. With `StartInPlanMode`
  false, the session starts in its normal mode and plans only when the model chooses to.

## What is allowed

| Phase | Mode | Allowed |
|---|---|---|
| planning | `plan` | tools marked read-only; everything else is denied without a question |
| working | `PlanOptions.TargetMode`, `acceptEdits` if empty | file edits; other calls that change something still ask |

An allow rule does not help during planning: Bash is not a read-only tool, so
`Bash(git log:*)` is denied there too. Deny rules hold in both phases. After approval,
calls such as Bash need `CanUseTool` or an allow rule, as [always](permissions.md).

Tools of your own must say `ReadOnly` to be of use while planning.

## Things to know

- Corvid has no system prompt of its own. Tell the model in yours that it should plan
  first; a denied call alone does not explain it.
- The plan is text in the conversation. To keep it, store it in `Approver`.
- In an [embedded session](embedding.md) a `TargetMode` of `bypassPermissions` runs as
  `dontAsk`.

[`examples/planner-memory`](../../examples/planner-memory/main.go) is a complete program.
