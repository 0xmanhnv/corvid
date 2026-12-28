# Corvid documentation

New here? Do [Get started](getting-started.md): one program, built up in six steps.

## Find what you need

| You want to | Read |
|---|---|
| Learn by building something | [Get started](getting-started.md) |
| Do one specific thing, now | [Recipes](recipes.md) |
| Find out why the agent does something odd | [When something goes wrong](recipes.md#when-something-goes-wrong) |
| Look up a feature and the option that turns it on | [Capability matrix](CAPABILITIES.md) |
| Understand how the parts fit | [Architecture](ARCHITECTURE.md) |
| Look up a type or a function | [pkg.go.dev](https://pkg.go.dev/github.com/0xmanhnv/corvid) |
| Read a complete program | [Examples](../examples/README.md) |

## Guides

Each guide covers one part: how to use it, then how it behaves in the corners.

**Build the agent**

- [Models](guides/models.md): connect a model, retries, rate limits, thinking, errors.
- [Tools](guides/tools.md): the built-in set, your own tools, typed output, large catalogs.
- [MCP](guides/mcp.md): tools from another program.
- [Skills](guides/skills.md): procedures the agent loads when it needs them.
- [Memory](guides/memory.md): facts that outlive a session.

**Keep control**

- [Permissions](guides/permissions.md): modes, rules, the approval callback, child processes.
- [Hooks](guides/hooks.md): your code at ten points of a run.
- [Plan mode](guides/plan-mode.md): read only until a plan is approved.
- [Embedding](guides/embedding.md): an agent inside an unattended service.

**Run it for a long time**

- [The agent loop](guides/agent-loop.md): turns, budgets, recovery, every way a run can end.
- [Sessions](guides/sessions.md): continue, resume after a restart, steer a run in progress.
- [Compaction](guides/compaction.md): staying inside the context window.
- [Prompt caching](guides/prompt-caching.md): what keeps a long conversation cheap.
- [Background jobs](guides/jobs.md): commands that outlast a turn.
- [Subagents](guides/subagents.md): delegation and coordination.

**Watch and test it**

- [Observability](guides/observability.md): events, usage, traces, tool results.
- [Testing](guides/testing.md): a scripted model, no network.

## For contributors

- [CONTRIBUTING.md](../CONTRIBUTING.md): build, test, layout, conventions.
- [fold upstream sync](guides/fold-upstream-sync.md): where the `fold` port comes from.
- [brand/](brand/README.md): logo, colours, how to use them.

These pages describe the code on the branch you are reading. Links, paths, diagrams and
complete programs are checked by a test (`docs_test.go`). If a page and the code disagree,
the code is right; please open an issue.
