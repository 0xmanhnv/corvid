# Examples

Each example is one file you can read from top to bottom. They share no code, so you
can copy the one closest to what you need.

| Example | Shows | Format | Run |
|---|---|---|---|
| [`quickstart`](quickstart/) | the program in the README: one tool, one question | Anthropic | `go run ./examples/quickstart` |
| [`minimal`](minimal/) | the standard file and shell tools | OpenAI | `go run ./examples/minimal` |
| [`custom-llm`](custom-llm/) | another model, another kind of agent, your own tool | OpenAI | `go run ./examples/custom-llm` |
| [`coding-agent`](coding-agent/) | an interactive coding agent: approval, a hook, a to-do list, compaction | OpenAI, or `-provider anthropic` | `go run ./examples/coding-agent -model your-model` |
| [`security-audit`](security-audit/) | a read-only reviewer that hands work to a subagent | OpenAI | `go run ./examples/security-audit` |
| [`planner-memory`](planner-memory/) | plan mode, and memory that outlives the session | Anthropic | `go run ./examples/planner-memory` |
| [`coordinator`](coordinator/) | several workers at once, started by code and by a model | OpenAI | `go run ./examples/coordinator` |

## Before you run one

- Set the key for the format: `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`. For another
  endpoint also set `ANTHROPIC_BASE_URL` or `OPENAI_BASE_URL`.
- Set `AGENT_MODEL` to a model your endpoint has. `quickstart` and `coding-agent` need it;
  the others have a default.
- They work in the current directory.

**`minimal` and `custom-llm` run every tool call without asking** (`permission.ModeBypass`).
For `minimal` that includes shell commands: run it in a directory you can afford to lose.
`coding-agent` shows the normal way, a `CanUseTool` function that asks first. See
[permissions](../docs/guides/permissions.md).

## Where to start

Read `quickstart`, then do [Get started](../docs/getting-started.md), which builds on it.
