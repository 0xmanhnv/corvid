# Corvid Architecture

> How the pieces fit together, with the files to read next to the prose. How to use each
> part is in the [guides](README.md#guides). If this page and the code disagree, the code is
> right; please open an issue.

Corvid is an **agent harness**: the machinery that turns a language model into an
autonomous agent. A host supplies a model, a system prompt, a set of tools, and a
safety policy; Corvid runs the loop that lets the model think, call tools, observe
results, and continue until it is done — while the host keeps control of every
boundary that matters.

- [1. The big picture](#1-the-big-picture)
- [2. Package map](#2-package-map)
- [3. The agent loop](#3-the-agent-loop)
- [4. Tools and the permission pipeline](#4-tools-and-the-permission-pipeline)
- [5. Context and compaction](#5-context-and-compaction)
- [6. Subagents and coordination](#6-subagents-and-coordination)
- [7. MCP, skills, memory, plan mode, hooks](#7-mcp-skills-memory-plan-mode-hooks)
- [8. Background jobs](#8-background-jobs)
- [9. Streaming and the event model](#9-streaming-and-the-event-model)
- [10. Transcript and resume](#10-transcript-and-resume)

---

## 1. The big picture

A single stateful `Session` (`agentcore/agentcore.go`) is the public entry point.
It composes a provider, a tool registry, a permission policy, hooks, and an optional
context manager, then streams the loop implemented in `harness`.

```mermaid
flowchart TB
    Host["Host application<br/>(CLI, service, your code)"]

    subgraph Core["agentcore.Session"]
        direction TB
        Opts["Options<br/>(prompt, tools, policy, hooks)"]
        Prompt["Session.Prompt → iter.Seq2[Event, error]"]
    end

    subgraph Loop["harness.Query — the loop"]
        direction TB
        Stream["stream model turn"]
        Sched["schedule + run tools"]
        Gate["Stop / budget gates"]
    end

    Provider["llm.Provider<br/>Anthropic · OpenAI · OpenAI-Responses"]
    Tools["tool.Registry<br/>file / shell / network / deferred"]
    Perm["permission.Evaluate<br/>four-stage pipeline"]
    Ctx["Compactor<br/>compaction · fold"]
    Hooks["hook.Registry<br/>ten lifecycle points"]

    Host --> Core
    Core --> Loop
    Loop --> Provider
    Loop --> Sched
    Sched --> Tools
    Sched --> Perm
    Loop --> Ctx
    Loop --> Hooks
```

Three principles are wired into the structure and worth stating up front:

- **The host owns the prompt.** The SDK injects no preset system prompt; it only
  ever adds a small `<system-reminder>` carrying the current date plus anything the
  host opts into (`agentcore.buildSystemReminder`), added to the conversation once and again only
  when its text changes or a compaction drops it, so it never moves the cached prefix. Scenario prompts live in
  `examples/`, never in the core.
- **Tools fail closed.** A tool built through `tool.Build` defaults to *not*
  read-only, *not* concurrency-safe, and *approval-required* (`tool/tool.go`). A
  tool becomes parallelizable or auto-allowed only by opting in.
- **Streaming is an iterator.** `Session.Prompt` and `harness.Query` are
  range-over-func iterators (`iter.Seq2[Event, error]`); cancellation is a plain
  `context.Context`.

---

## 2. Package map

Each top-level directory is one Go package with one job. Dependencies flow one
way: `llm`, `permission` and `fold` import nothing else in the tree; `agentcore`
composes the core packages; the add-ons (`subagent`, `coordinator`, `mcp`, `hook`,
`foldadapter`) sit outside it and are wired in through `agentcore.Options`.

The graph shows the direct imports between packages. Edges into the two leaves
that most packages import, `llm` and `permission`, are left out to keep it
readable; the table lists them.

```mermaid
flowchart TD
    foldadapter --> agentcore
    foldadapter --> compaction
    foldadapter --> fold
    foldadapter --> tool

    agentcore --> harness
    agentcore --> compaction
    agentcore --> plan
    agentcore --> memory
    agentcore --> skill
    agentcore --> transcript
    agentcore --> tool

    coordinator --> subagent
    coordinator --> harness
    coordinator --> tool
    subagent --> harness
    subagent --> transcript
    subagent --> tool

    harness --> tool
    mcp --> tool
    plan --> tool
    memory --> tool
    skill --> tool

    hook
    subgraph Leaves["imported by most packages"]
        llm
        permission
    end
```

| Package | Owns | Depends on |
|---|---|---|
| `llm` | Vendor-neutral message model (`Message`, `ContentBlock`, `StreamEvent`, `Usage`), the `Provider` interface, the Anthropic / OpenAI / OpenAI-Responses adapters, and the stable error taxonomy (`llm.Error`, `llm.Code`). | stdlib only |
| `tool` | The `CoreTool` contract, the fail-closed `Build` factory, the `Registry`, input validation/coercion, typed output, spill stores, the background-task `Manager`, and the built-in tools. | `llm`, `permission` (+ `golang.org/x/net`, a PTY library and a terminal emulator) |
| `permission` | The safety boundary: decisions, modes, rule matching, and the four-stage `Evaluate` pipeline. | stdlib only |
| `harness` | The loop: streaming a turn, scheduling and executing tools, recovery, Stop/budget gates, cancellation. | `llm`, `tool`, `permission` |
| `compaction` | Built-in context-window management (MicroCompact, AutoCompact, Reactive) with a circuit breaker. | `llm` |
| `hook` | Ten lifecycle callbacks; a `Registry` that satisfies `harness.HookRunner`. | `llm`, `permission` |
| `subagent` | Delegation to isolated child agents via an `Agent` tool, with a depth guard. | `harness`, `llm`, `permission`, `tool`, `transcript` |
| `coordinator` | A top-level agent that fans work out to `worker` subagents (LLM-driven or programmatic). | `subagent`, `harness`, `llm`, `permission`, `tool` |
| `mcp` | Model Context Protocol: a stdio JSON-RPC client and in-process servers, each tool adapted as `mcp__<server>__<tool>`. | `llm`, `permission`, `tool` |
| `plan` | Plan mode: read-only exploration, then approval flips the permission mode mid-loop. | `permission`, `tool` |
| `memory` | File-backed long-term memory with a `MEMORY.md` index and recall/record tools. | `permission`, `tool` |
| `skill` | Named instruction packages loaded from `SKILL.md`; a `Skill` tool injects one on demand. | `llm`, `permission`, `tool` (+ `gopkg.in/yaml.v3`) |
| `transcript` | Append-only JSONL persistence and reconstruction for resume. | `llm` |
| `fold` | An opt-in, model-driven context-compression engine: a pure core that decides *when* and *what* to compress while the model writes the summaries. | stdlib only |
| `foldadapter` | Wires `fold` into a `Session` (a `Compactor` + a `Compress` tool + resident prompt). | `fold`, `agentcore`, `compaction`, `llm`, `permission`, `tool` |
| `agentcore` | The public `Session` / `Options` / `Run` entry point. It builds the tool registry, permission settings, context manager, plan mode, memory, skills and transcript for a session and runs the loop. | `harness`, `compaction`, `plan`, `memory`, `skill`, `transcript`, `tool`, `permission`, `llm` |
| `corvidtest` | A scripted `llm.Provider` for tests without a model. | `llm` |
| `otel` | OpenTelemetry adapter for `harness.Tracer`. A module of its own, so the core does not depend on OpenTelemetry. | `harness` |

`cmd/agentcore` is a runnable CLI demo; `examples/` holds scenario wiring. Neither is
imported by the library.

---

## 3. The agent loop

The loop lives in `harness/query.go` (`loop.run`). One iteration is a **turn**: an
optional compaction pass, one model call, then — if the model asked for tools — a
tool-execution phase and another iteration. The loop ends when the model stops
asking for tools (and no gate forces continuation) or when a budget or error path
terminates it.

```mermaid
flowchart TD
    Start([Prompt / Query]) --> Pre["Compactor.Pre<br/>(MicroCompact → AutoCompact)"]
    Pre --> StreamCall["stream a model turn<br/>streamAndExecute"]
    StreamCall --> Err{stream error?}
    Err -->|overflow, first time| React["Compactor.Reactive<br/>force one AutoCompact, retry"]
    React --> StreamCall
    Err -->|other| ModelErr(["keep the calls that ran<br/>finish: model_error"])
    Err -->|no| Append["append assistant message<br/>emit KindUsage"]
    Append --> Refused{refusal?}
    Refused -->|yes| RefusalEnd([finish: refusal])
    Refused -->|no| HasTools{tool calls?}

    HasTools -->|no| MaxTok{max_tokens<br/>truncation?}
    MaxTok -->|yes| Escalate["escalate / resume-recovery"]
    Escalate --> StreamCall
    MaxTok -->|no| StopHooks["Stop hooks · task notifications · token budget"]
    StopHooks -->|continue| StreamCall
    StopHooks -->|done| Done([finish: completed])

    HasTools -->|yes| RunTools["execute tools<br/>append tool_result message"]
    RunTools --> Budget{MaxTurns /<br/>MaxDuration hit?}
    Budget -->|yes| Settle["optional wrap-up phase"]
    Settle --> Done2([finish: max_turns / timeout])
    Budget -->|no| NextTurn["turnCount++"]
    NextTurn --> Pre
```

Key invariants, each enforced in `loop.run`:

- **Non-destructive context.** The loop keeps the full history in `l.messages` and
  sends only the API-visible projection to the model. Compaction inserts boundaries
  and summaries; it never deletes history.
- **Every `tool_use` gets a `tool_result`.** A denied, blocked, or aborted call
  still produces a synthetic error result (`harness/tools.go: toolFailure`) so the
  conversation the provider sees is always well-formed.
- **Budgets are checked at the turn boundary, never mid-stream.** `MaxTurns` and
  `MaxDuration` are evaluated after a tool phase completes, so a turn is never cut
  in flight. The one exception is a tool that overruns `MaxDuration`: its
  `toolCtx` deadline interrupts it, and the loop then enters the wrap-up phase on
  the live parent context rather than aborting.
- **Termination is typed.** Every exit carries a `harness.TerminalReason` on the final
  `KindResult` event, with the error if there was one and the provider's stop reason
  ([all of them](guides/agent-loop.md#termination-reasons)).
- **An incomplete tool call never runs.** A call still arriving when the stream
  breaks is dropped; a call whose arguments were cut off by `max_tokens` is answered
  with a `truncated` error. Calls that did run before a stream error stay in the
  conversation and the transcript with their results.

### Continuation gates

When the model stops asking for tools, the loop does not immediately finish. In
order (`loop.run`): Stop hooks may force continuation with injected feedback;
background-task completions are drained in and provoke another turn; and if a
`TokenBudget` is set, the agent is nudged to keep working until roughly 90% of the
budget or diminishing returns. Only when none fire does the loop finish `completed`.

---

## 4. Tools and the permission pipeline

A tool is anything satisfying `tool.CoreTool` (`tool/tool.go`): a name, a
description, a JSON-Schema input, two behavioral predicates (`IsReadOnly`,
`IsConcurrencySafe`), a permission self-check (`CheckPermissions`), and `Call`.
Most tools are built with `tool.Build(Spec{...})`, which fills unset fields with
fail-closed defaults.

### Executing one call

`harness/tools.go: loop.execOne` is the single choke point every tool call passes
through:

```mermaid
flowchart TD
    Call([tool_use block]) --> Resolve{tool in registry?}
    Resolve -->|no| Unknown[error: unknown tool + hint]
    Resolve -->|yes| Coerce["coerce + validate input<br/>(unless RawInput)"]
    Coerce -->|invalid| BadInput[error: invalid input]
    Coerce -->|ok| Eval["permission.Evaluate(...)"]
    Eval -->|not allow| Denied["synthetic error result<br/>CodePermissionDenied"]
    Eval -->|allow| PreHook["PreToolUse hook"]
    PreHook -->|block| Blocked[error: blocked by hook]
    PreHook -->|rewrite| Recheck["validate + evaluate again<br/>(RewrittenInput recheck)"]
    Recheck -->|allow| Run
    Recheck -->|not allow| Denied
    PreHook -->|ok| Run["tool.Call"]
    Run -.->|ExecuteExtraTool| Deferred["ToolContext.RunDeferred:<br/>the deferred tool, checked<br/>under its own name"]
    Run --> Rewrite["RewriteToolResult<br/>(if the host set one)"]
    Rewrite --> Cap["cap / spill oversized output"]
    Cap --> Post["OnToolResult · PostToolUse hook"]
    Post --> Result([tool_result block])
```

Two details make this robust: input is **coerced** before validation (common
mistypings like a number sent as a string are repaired, `tool.RepairInput`), and
**every** tool's output — built-in, MCP, custom, or host — passes through one output
cap so no single tool can overflow the context window.

How strictly it fails closed is set by `permission.Policy` (`Options.Policy`; see the
[permissions guide](guides/permissions.md#strict-and-compatible-permissionpolicy)).
With the strict values:

- No tool runs without a permission decision. `ExecuteExtraTool` runs nothing itself:
  it hands the deferred tool to the loop (`ToolContext.RunDeferred`, which a tool
  wrapper passes on), and the loop checks it under its own name, so a deny rule keyed
  on that name holds whichever path the model takes (`DeferredPermissions`); hooks
  see it under its own name too (`DeferredHooks`). Called with no loop behind it,
  `ExecuteExtraTool` refuses.
- Input a `PreToolUse` hook rewrites is validated and evaluated again
  (`RewrittenInput`).
- A call that reaches the choke point after the run was cancelled does not start
  (`CallsAfterCancel`), and a panic in a permission check, hook or rewriter fails that
  call, not the process (`CallPanics`).

### The four-stage pipeline

`permission.Evaluate` (`permission/permission.go`) combines the tool's own verdict with the
host's rules and the active mode, in four stages: deny, mode, allow, ask. The order is the
policy: an explicit deny wins over every mode, bypass included, and a call that reaches the
last stage with nobody to ask is denied. The [permissions guide](guides/permissions.md) has
the diagram, the six modes and the rule syntax.

### The built-in toolset

`tool.DefaultTools()` returns the file, search and shell tools, and a `Session` adds the
background-task tools. Everything else is opt-in through a constructor or an `Options`
field; the [tools guide](guides/tools.md#the-built-in-toolset) lists them. **Deferred
tools** keep their schemas out of the request until the model looks for them, through
`SearchExtraTools` and `ExecuteExtraTool`.

An `Embedded` session (`agentcore.Options.Embedded`) adds none of these by default: it holds
only the tools the host passes, never runs in `bypassPermissions`, and has a default turn
limit. See the [embedding guide](guides/embedding.md).

---

## 5. Context and compaction

Corvid keeps a conversation inside the model's window **non-destructively**: history is
retained in full, and only the projection sent to the provider shrinks. There are two
context managers. A session holds exactly one, enforced in `agentcore.NewSession`.

### Built-in compaction (`compaction`)

`Compactor.Pre` runs before every request, `Reactive` after a prompt-too-long error
(`compaction/compaction.go`):

- **MicroCompact** clears the bodies of old tool results that can be read again, in batches,
  so the history stays byte-stable between passes and the prompt cache keeps matching.
- **AutoCompact** summarizes the older part behind a `compact_boundary` marker. Only what
  follows the last boundary is sent (`llm.MessagesForAPI`). Skills whose instructions were
  summarized over are added again word for word.
- **Reactive** forces one AutoCompact and retries the turn once.
- A **circuit breaker** stops asking a summarizer that keeps failing.

`Snip` and `Context-Collapse` are intentionally absent; the package comment in
`compaction/compaction.go` says why.

### Model-driven compression (`fold` / `foldadapter`)

`fold` turns this around: the **model** writes the summaries through a `Compress` tool, and
`fold` decides when to compress and which range, keeps the state, and prunes. The core is a
pure library with no I/O and no model calls. It plugs in as a `harness.ContextView`, which
projects each request without changing the history.

`foldadapter.Enable(opts, …)` is the single entry point: it attaches the `Compactor`, the
`Compress` tool and the prompt sections together, and takes the place of the built-in
`compaction`. Originals are kept in an archive directory the host names.

Thresholds, settings and how to choose are in the [compaction guide](guides/compaction.md).

---

## 6. Subagents and coordination

A **subagent** (`subagent/subagent.go`) is the same loop run with its own prompt, tools and
permission mode, in a conversation of its own. The parent sees it as an `Agent` tool. A depth
guard on the context bounds recursion (`MaxDepth`, default 3). A child inherits its parent's
rules and runs in the stricter of the two permission modes (`harness.StricterMode`), so
delegation never loosens the policy.

**Coordinator mode** (`coordinator/coordinator.go`) is a pattern on top: an agent that only
hands out work. Either the model starts `worker` subagents through the `Agent` tool, or your
code does with `RunParallel` (at most `MaxParallel` at once, default 4).

See the [subagents guide](guides/subagents.md).

---

## 7. MCP, skills, memory, plan mode, hooks

Each of these is a package that offers tools or callbacks and is wired in through
`agentcore.Options`. The loop knows none of them by name.

| Part | How it joins the loop | Guide |
|---|---|---|
| MCP (`mcp/mcp.go`) | each server tool becomes a `tool.CoreTool` named `mcp__<server>__<tool>` | [MCP](guides/mcp.md) |
| Skills (`skill/skill.go`) | a `Skill` tool puts a `SKILL.md` body into the conversation as a message of its own; `Registry.OnInvoke` can unlock deferred tools | [skills](guides/skills.md) |
| Memory (`memory/memory.go`) | two tools over a directory of Markdown files; `AutoInject` adds matching facts to a prompt | [memory](guides/memory.md) |
| Plan mode (`plan/plan.go`) | a `Controller` holds the live permission mode; the loop reads it through `QueryInput.PermissionModeFunc`, so an approval takes effect in the middle of a run | [plan mode](guides/plan-mode.md) |
| Hooks (`hook/hook.go`) | a `Registry` implements `harness.HookRunner` | [hooks](guides/hooks.md) |

Who fires the ten hook points: the loop fires `PreToolUse`, `PostToolUse`,
`PostToolUseFailure`, `Stop`, `PreCompact` and `PostCompact`; `Session.Prompt` fires
`SessionStart` and `UserPromptSubmit`; the `Agent` tool fires `SubagentStart`. Nothing fires
`SessionEnd` for you: call `Registry.FireSessionEnd`.

---

## 8. Background jobs

A per-session `tool.Manager` runs long commands out of band. The loop puts their completion
notices into the conversation between turns (`loop.injectTaskNotifications`), and takes an
extra turn if the model was about to stop, so it can react. The manager bounds the output
and, on Linux, the memory of every command. Tools, limits and how to turn it off are in the
[jobs guide](guides/jobs.md).

---

## 9. Streaming and the event model

`harness.Query` yields `harness.Event` values (`harness/event.go`). A host ranges over
the iterator and reacts to each kind; the final event is always `KindResult`, unless
the host stops ranging early (`QueryInput.OnExit` still sees how the run ended).

```mermaid
sequenceDiagram
    participant Host
    participant H as harness loop
    participant Model as llm.Provider
    participant Tool

    Host->>H: range Session.Prompt(ctx, input)
    H->>Model: stream turn
    Model-->>H: text / thinking / tool_use deltas
    H-->>Host: KindThinking, KindText
    H-->>Host: KindToolUse
    H->>Tool: execute (parallel if concurrency-safe)
    Tool-->>H: result (+ progress)
    H-->>Host: KindProgress, KindToolResult
    H-->>Host: KindUsage (cumulative)
    H->>Model: next turn (results appended)
    Model-->>H: final text, no tools
    H-->>Host: KindResult (Terminal)
```

Tools begin executing the moment their `tool_use` block finishes streaming
(`harness/streaming.go`), subject to a **FIFO + exclusivity** rule: concurrency-safe
tools run alongside each other, a non-safe tool requires exclusive access, and
results are surfaced in FIFO order. The default concurrency bound is 10
(`MaxConcurrency`).

A `NonStreaming` option runs each model call as a single request instead of a token
stream; the host receives the same event sequence, just delivered when the full
response arrives.

---

## 10. Transcript and resume

With a `transcript.Store`, the loop writes every message to an append-only JSONL file as it
is born, through a `Recorder` (`harness/query.go`).

- **Compaction** adds the boundary marker, the summary and a second copy of the kept tail,
  so a resumed session continues from the short view and does not summarize again.
  MicroCompact's clearing is never recorded.
- **`Session.Resume`** rebuilds the messages and the usage. A tool call without a result is
  answered with one that says it was interrupted and may have run, so the provider never
  sees a dangling `tool_use`. For a tool that declares an effect class, a ledger beside the
  transcript says more.
- **Each append** is a single write of the record and its newline. A line that cannot be
  read is skipped and reported, and does not fail the file.
- **`Store.Rewind`** appends a record that moves the conversation back; it deletes nothing.
- **Subagents** write files of their own under the same store.

How to use it: [sessions guide](guides/sessions.md).

---

## Where to read next

- [The documentation index](README.md), with every guide.
- The package comments: each package opens with a summary of its job.
