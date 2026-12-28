<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/banner-dark.svg">
    <img alt="corvid, an agent harness for Go" src="docs/brand/banner-light.svg" width="640">
  </picture>
</p>

# Corvid

[![Go Reference](https://pkg.go.dev/badge/github.com/0xmanhnv/corvid.svg)](https://pkg.go.dev/github.com/0xmanhnv/corvid)
[![CI](https://github.com/0xmanhnv/corvid/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/0xmanhnv/corvid/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

Corvid is a Go library that turns a language model into an agent. It runs the loop: ask
the model, run the tools it calls, give it the results, repeat until the work is done. You
bring the model, the prompt, the tools and the rules about what it may do.

- **Any model** that speaks the Anthropic Messages, OpenAI Chat Completions or OpenAI
  Responses format, hosted or your own.
- **Nothing changes without permission.** A tool that is not marked read-only asks first,
  and a call nobody can approve is denied.
- **Built for long work.** Context compaction, prompt caching, retries, background jobs,
  and sessions that resume after a restart.
- **A library, not a platform.** No server and no account, few dependencies, and no hidden
  prompt: the system prompt is yours.

[Get started](docs/getting-started.md) · [Documentation](docs/README.md) · [Recipes](docs/recipes.md) · [Examples](examples/README.md) · [Changelog](CHANGELOG.md)

## Quick start

You need Go 1.27 or newer and an API key.

```bash
go get github.com/0xmanhnv/corvid
```

This is a whole agent with one tool ([`examples/quickstart`](examples/quickstart/main.go)):

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/0xmanhnv/corvid/agentcore"
	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/tool"
)

// orderStatus is a tool: a name and a schema for the model, a function for you.
var orderStatus = tool.Build(tool.Spec{
	Name:        "order_status",
	Description: "Returns the status of an order.",
	Schema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
		"required":   []any{"order_id"},
	},
	ReadOnly: func(json.RawMessage) bool { return true }, // reads only: runs without asking
	Run: func(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
		var in struct {
			OrderID string `json:"order_id"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return tool.Result{}, err
		}
		return tool.Text("order " + in.OrderID + ": shipped, arrives on Friday"), nil
	},
})

func main() {
	provider, err := llm.NewProvider(llm.Config{
		Format: llm.FormatAnthropic, // or llm.FormatOpenAI
		Model:  os.Getenv("AGENT_MODEL"),
	})
	if err != nil {
		log.Fatal(err)
	}

	session := agentcore.NewSession(agentcore.Options{
		Provider:     provider,
		SystemPrompt: []string{"You answer questions about orders. Look them up, never guess."},
		Tools:        []tool.CoreTool{orderStatus},
	})
	defer session.Close()

	for ev, err := range session.Prompt(context.Background(), "Where is order 1042?") {
		if err != nil {
			log.Fatal(err)
		}
		switch ev.Kind {
		case harness.KindToolUse:
			fmt.Printf("[%s %s]\n", ev.ToolUse.Name, ev.ToolUse.Input)
		case harness.KindText:
			fmt.Print(ev.Text)
		case harness.KindResult: // always the last event
			fmt.Println()
			if ev.Terminal.Err != nil {
				log.Fatal(ev.Terminal.Err)
			}
		}
	}
}
```

```console
$ export ANTHROPIC_API_KEY=... AGENT_MODEL=...
$ go run .
[order_status {"order_id":"1042"}]
Order 1042 has shipped and arrives on Friday.
```

The model's words will differ from run to run. Leave `Tools` out and the agent gets the
standard set instead: read, write and edit files, search, and run shell commands.

**Next:** [Get started](docs/getting-started.md) builds on this program step by step:
approval before a change, memory of the conversation, limits, and a test that needs no
model.

## What is in the box

| You want to | Corvid has |
|---|---|
| Use one model today and another tomorrow | [One message model over three wire formats](docs/guides/models.md), with retries, rate limits and stable error codes |
| Give the agent abilities | [Your own tools](docs/guides/tools.md), a built-in file and shell set, web fetch and search, and [MCP servers](docs/guides/mcp.md) |
| Decide what it may do | [Permission modes, allow and deny rules, an approval callback](docs/guides/permissions.md), and [hooks](docs/guides/hooks.md) that block or rewrite a call |
| See the plan before the work | [Plan mode](docs/guides/plan-mode.md): read only until you approve |
| Work past the context window | [Compaction](docs/guides/compaction.md) that never deletes history, and a [prompt cache](docs/guides/prompt-caching.md) that stays warm |
| Stop and continue later | [Transcripts](docs/guides/sessions.md) you can resume, and messages to a run in progress |
| Split up the work | [Subagents and a coordinator](docs/guides/subagents.md), [background jobs](docs/guides/jobs.md) |
| Teach it procedures and facts | [Skills](docs/guides/skills.md) and [long-term memory](docs/guides/memory.md) |
| Run it unattended in a service | [An embedded profile](docs/guides/embedding.md) with strict defaults, budgets, and answers checked against a schema |
| Know what happened | [Events, usage and OpenTelemetry traces](docs/guides/observability.md) |
| Test it | [A scripted model](docs/guides/testing.md) that runs offline and gives the same result every time |

The [capability matrix](docs/CAPABILITIES.md) lists every feature with the option that
turns it on.

## How it works

```mermaid
flowchart LR
    You["Your program"] -->|prompt| Loop["Agent loop"]
    Loop -->|conversation| Model["Model"]
    Model -->|text, tool calls| Loop
    Loop -->|each call| Rules{"Allowed?"}
    Rules -->|yes| Tools["Tools"]
    Rules -->|"no: the model is told why"| Loop
    Tools -->|result| Loop
    Loop -->|events as they happen| You
```

`Session.Prompt` returns an iterator. You range over it and get text, tool calls, results
and token usage as they happen; the last event says why the run ended. Cancel the context
to stop. [Architecture](docs/ARCHITECTURE.md) explains the parts.

## Is it for you?

**Yes**, if you are adding an agent to a Go program and want to keep control over what it
runs, what it costs and what it remembers.

**Probably not**, if one model call without tools is enough (use the provider's SDK), if
you want a ready-made assistant rather than a library, or if you do not write Go.

## Try it in a terminal

The repository has a small command-line agent with the standard tools. It asks before it
changes anything:

```bash
git clone https://github.com/0xmanhnv/corvid && cd corvid
ANTHROPIC_API_KEY=... go run ./cmd/agentcore -provider anthropic -model your-model
```

## Versions

Releases are tags on `main` (`vX.Y.Z`); work happens on `dev`. Corvid is before v1.0, so a
minor release can change an API. The [changelog](CHANGELOG.md) says what changed; pin a
version in your `go.mod`.

## Contributing and security

Bug reports and pull requests are welcome: [CONTRIBUTING.md](CONTRIBUTING.md) has the
setup and the conventions. Please report a vulnerability in private, as
[SECURITY.md](SECURITY.md) describes.

## Acknowledgements

Corvid is a maintained fork of [Autumn-27/norma](https://github.com/Autumn-27/norma) by
Autumn-27, the original author and copyright holder. The `mirror` branch tracks upstream.
Until November 2026 the fork was published as `github.com/0xmanhnv/norma`.

Corvid's archive-backed context-compression package (`fold` / `foldadapter`) uses code
from **acp-kernel** by ranxianglei (<https://github.com/ranxianglei/acp-kernel>),
including code that acp-kernel took from **billion-context**
(<https://github.com/ranxianglei/billion-context>). Both are MIT-licensed; acp-kernel
releases from v0.0.98 on add an attribution term, which this notice and
[`THIRD-PARTY-LICENSES.md`](THIRD-PARTY-LICENSES.md) satisfy for Corvid. If you build a
user-facing product on Corvid that ships this package, see the downstream obligation in
that file.

## License

Apache License 2.0, see [`LICENSE`](LICENSE). Copyright 2026 Autumn-27. Bundled
third-party code keeps its own license, listed in
[`THIRD-PARTY-LICENSES.md`](THIRD-PARTY-LICENSES.md).
