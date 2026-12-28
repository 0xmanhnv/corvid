# Recipes

Short answers. Each one is a few lines to add to a working agent; if you do not have one
yet, do [Get started](getting-started.md) first. In the snippets `opts` is the
`agentcore.Options` you pass to `agentcore.NewSession`, and `provider` is the result of
`llm.NewProvider`.

**Run**

- [Get one answer and nothing else](#get-one-answer-and-nothing-else)
- [Stop on Ctrl-C](#stop-on-ctrl-c)
- [Limit time, turns and cost](#limit-time-turns-and-cost)
- [Get the answer as JSON](#get-the-answer-as-json)
- [Continue after a restart](#continue-after-a-restart)

**Tools and rules**

- [Allow some commands and refuse others](#allow-some-commands-and-refuse-others)
- [Let the agent search and read the web](#let-the-agent-search-and-read-the-web)
- [Use the tools of an MCP server](#use-the-tools-of-an-mcp-server)
- [Let the agent ask the user a question](#let-the-agent-ask-the-user-a-question)
- [Hide something from the model](#hide-something-from-the-model)

**What the model knows**

- [Give a rule that is never summarized away](#give-a-rule-that-is-never-summarized-away)
- [Show state that changes](#show-state-that-changes)
- [Have long conversations](#have-long-conversations)

**[When something goes wrong](#when-something-goes-wrong)**

## Get one answer and nothing else

`agentcore.Run` makes a session, sends one prompt, closes the session and returns the
final text:

```go
answer, err := agentcore.Run(ctx, opts, "Summarize the README in one sentence.")
```

It returns an error when the run failed. A run that hit a turn or time limit is not a
failure: `err` is nil and `answer` may be empty. Use a session if you need to tell these
apart.

## Stop on Ctrl-C

Cancel the context you pass to `Prompt`. The model stream stops and running tools are
interrupted:

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()
for ev, err := range session.Prompt(ctx, text) {
	// ...
}
```

To let the current step finish first, call `session.StopAfter()` from another goroutine.
The run then ends with the reason `stop_after` and no error.

## Limit time, turns and cost

```go
opts.MaxTurns = 30
opts.MaxDuration = 10 * time.Minute
opts.Budget = harness.NewBudget(func(total llm.Usage) *harness.StopRequest {
	if total.InputTokens+total.OutputTokens > 500_000 {
		return &harness.StopRequest{Detail: "token limit reached"}
	}
	return nil
})
```

The budget is shared with every subagent the session starts. To count money, multiply by
your own prices; see [a hard spending limit](guides/agent-loop.md#a-hard-spending-limit).

To let the agent write down what it has before a turn or time limit ends the run, add a
wrap-up phase:

```go
opts.Settlement = &harness.Settlement{
	Prompt: "Time is up. Summarize what you found and what is left to do.",
}
```

## Get the answer as JSON

```go
opts.FinalOutput = &agentcore.FinalOutput{
	Schema: json.RawMessage(`{
		"type": "object",
		"required": ["title", "done"],
		"properties": {"title": {"type": "string"}, "done": {"type": "boolean"}}
	}`),
}
```

The checked document is in `Terminal.Output`. Say in the system prompt what to answer: the
schema is used for checking and is not shown to the model.
[More about it](guides/embedding.md#a-structured-final-answer).

## Continue after a restart

```go
opts.Transcript = transcript.NewStore("sessions")
opts.SessionID = "order-1042"
session := agentcore.NewSession(opts)
if err := session.Resume("order-1042"); err != nil {
	return err
}
```

If there is no transcript with that name yet, the session starts empty and there is no error. [Sessions](guides/sessions.md) has
the details, including what happens to a tool call that was cut off.

## Allow some commands and refuse others

```go
opts.AllowedTools = []string{"Bash(go test:*)", "Bash(git status)"}
opts.DisallowedTools = []string{"Bash(git push:*)", "Read(*.env)"}
```

A deny rule wins over everything, bypass mode included. A shell command that chains
several commands never matches an allow rule, so `go test; rm -rf x` still asks. See
[rule matching](guides/permissions.md#rule-matching).

Rules match the text of a command, so treat them as a policy for a cooperative model, not
as a sandbox. `WorkingDir` is where tools start, not a wall either. If the agent handles
untrusted input, run it in a container or under
[another user](guides/permissions.md#child-processes).

## Let the agent search and read the web

```go
opts.EnableWebSearch = true // DuckDuckGo, no key needed
opts.EnableWebFetch = true
opts.AllowedTools = append(opts.AllowedTools, tool.WebSearchName, tool.WebFetchName)
```

Both tools ask for approval unless a rule allows them. For another search service set
`WebSearchBackend` to `"brave-free"`, `"tavily"` or `"deepseek"` and fill in its key
(`BraveSearchAPIKey`, `TavilySearchAPIKey`, or the three `DeepSeekSearch` fields). With an
unknown name or a missing key the search tool is left out of the session and nothing
reports it, so check that name first if the tool is missing.

## Use the tools of an MCP server

```go
files, err := mcp.NewStdioClient(ctx, "files", "my-mcp-server", nil, "--root", "/data")
if err != nil {
	return err
}
defer files.Close()
fileTools, err := files.Tools(ctx)
if err != nil {
	return err
}
opts.Tools = append(tool.DefaultTools(), fileTools...)
```

The tools are named `mcp__files__<tool>` and ask for approval like any other. Setting
`Tools` replaces the standard set, which is why it is added back here.
[MCP guide](guides/mcp.md).

## Let the agent ask the user a question

```go
opts.AskUser = func(ctx context.Context, q tool.Question) tool.Answer {
	fmt.Println(q.Question)
	for i, o := range q.Options {
		fmt.Printf("  %d. %s\n", i+1, o.Label)
	}
	var n int
	if _, err := fmt.Scanln(&n); err != nil || n < 1 || n > len(q.Options) {
		return tool.Answer{}
	}
	return tool.Answer{Selected: []string{q.Options[n-1].Label}}
}
```

This is separate from `CanUseTool`: here the model needs a decision, there you decide
about a call.

## Hide something from the model

`RewriteToolResult` sees every tool result before the model does:

```go
opts.RewriteToolResult = func(ctx context.Context, id, name string, input json.RawMessage, res tool.Result) tool.Rewrite {
	blocks := slices.Clone(res.Content)
	for i := range blocks {
		blocks[i].Text = strings.ReplaceAll(blocks[i].Text, apiKey, "[key]")
	}
	return tool.ReplaceContent(blocks)
}
```

It changes what the model reads and what the transcript stores. `OnToolResult` still gets
a typed value unchanged. It runs from several goroutines at once, so it must be safe for
that.

## Give a rule that is never summarized away

```go
opts.Constraints = []string{"Never contact a customer directly."}
```

Constraints are sent with every request, outside the conversation, and subagents get them
too. Compaction cannot drop them. They are still instructions to a model: to make sure
something cannot happen, use a deny rule or a [hook](guides/hooks.md).

## Show state that changes

```go
opts.WorkingFrame = func(ctx context.Context) string {
	return "Open tickets: " + strconv.Itoa(openTickets())
}
```

It is called before every model call and its text goes with that request only, so the
conversation does not fill up with old values and the
[prompt cache](guides/prompt-caching.md) stays valid.

## Have long conversations

```go
opts.Compaction = &compaction.Config{ContextWindow: 200_000} // your model's window
```

Without it, a conversation that outgrows the window fails with `context_overflow`.
[Compaction guide](guides/compaction.md).

## When something goes wrong

Two settings answer most questions. `OnWarn` reports settings that Corvid changed or
ignored, and is silent unless you set it:

```go
opts.OnWarn = func(msg string) { log.Println("corvid:", msg) }
```

And the last event says how the run ended:

```go
if ev.Kind == harness.KindResult {
	t := ev.Terminal
	log.Printf("ended: %s, turns %d, code %q, err %v", t.Reason, t.Turns, llm.CodeOf(t.Err), t.Err)
}
```

### Nothing is printed and there is no error

Look at `Terminal.Err` on the `KindResult` event. A failed run is reported there. The
`err` of the `range` is only for a session that cannot run at all, such as one with an
invalid `FinalOutput` schema (`session.Err()` tells you that earlier).

### There is no error but the work is not finished

Look at `Terminal.Reason`. `max_turns`, `timeout`, `budget_exhausted` and `stop_after`
end a run with `Err` nil. `Terminal.StopReason` `max_tokens` means the answer was cut off
at the output limit: raise `MaxTokens`.

### The run failed

`llm.CodeOf(ev.Terminal.Err)` gives a stable code:

| Code | Usually | Do |
|---|---|---|
| `auth` | a missing or wrong API key | check the key and which format reads which [environment variable](guides/models.md#connect-a-model) |
| `invalid_request` | a wrong model name, or a setting the endpoint does not know | read the message; drop `ThinkingType`, `ReasoningEffort` or `CacheControl` |
| `rate_limited`, `unavailable` | the provider is busy or down; retries are already spent | try again later, or set a [rate limit](guides/models.md#retries-and-rate-limits) |
| `context_overflow` | the conversation is larger than the window | turn on [compaction](guides/compaction.md) |
| `unsupported_content` | an image or a document sent to an OpenAI format | use an Anthropic-format model |
| `refusal` | the model declined | change the request; sending it again rarely helps |

### The model says it is not allowed to use a tool

No rule allowed the call and nobody could approve it. Set `CanUseTool`, add the tool to
`AllowedTools`, or mark the tool `ReadOnly` if it is. In `plan` mode everything that is
not read-only is denied, and in `dontAsk` and `auto` everything that would need a question.

### The model does not use my tool

The model chooses by name and description. Say in the description when to use it, and
mention it in the system prompt. Check that the tool is in `Tools`: setting that field
replaces the standard set. A name in `DeferredTools` is hidden until the model looks for
it.

### The model calls my tool with wrong arguments

Corvid repairs small mistakes and refuses the rest with a message the model can act on.
Describe each property in the schema, and list allowed values in an `enum`. See
[input handling](guides/tools.md#input-handling).

### A run hangs

If the model's stream went silent, set `llm.Config.StreamIdleTimeout` (one to two
minutes). If a tool hangs, set `MaxDuration`, and make your tool respect its `ctx`. If a
`CanUseTool` or `AskUser` callback waits for a person, that is the reason.

### It costs more than expected

Compare `CacheReadTokens` with `InputTokens` in the usage. If little is read from the
cache, something changes near the start of the request, often a date or a counter in the
system prompt. [Prompt caching](guides/prompt-caching.md) lists what breaks it.

### Commands miss an environment variable

Commands the model runs get a short list of variables, so they cannot read your keys. Pass
what they need in `BashEnv`: `opts.BashEnv = []string{"GOFLAGS=-mod=mod"}`.
