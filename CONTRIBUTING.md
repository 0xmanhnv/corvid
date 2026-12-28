# Contributing to Corvid

Thanks for your interest in improving Corvid. This guide covers how to build and test
the project, how it is laid out, and the conventions the code follows. For a mental
model of the system before you change it, read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Fork model

Corvid is a maintained fork of [Autumn-27/norma](https://github.com/Autumn-27/norma).

- **`dev`** is where fork development happens. Base your branches on `dev` and open
  pull requests against it.
- **`main`** is the stable line: `dev` is merged into it when a release is cut.
- **`mirror`** tracks upstream's `main` unchanged; upstream fixes are ported from it
  selectively. Do not open pull requests against it.
- Releases are tagged `vX.Y.Z` on `main`, starting at `v0.5.0` (the fork's own version
  line). Before that, releases were `v0.4.4-p.N` pre-release tags. Only the maintainer
  cuts a tag, and the tag is signed. The inherited tags whose `go.mod` declares an earlier
  module path are retracted in `go.mod`; a new tag never goes on a commit whose `go.mod`
  declares another path.
- Keep the upstream copyright and `LICENSE` intact. Corvid is Apache-2.0; contributions
  are accepted under the same license.
- Preserve third-party notices. Some paths are derived from other projects under their
  own license (e.g. `fold` / `foldadapter`, ported from acp-kernel under the MIT License).
  Keep their in-source attribution comments intact, and if you add or extend such code,
  record it in [`THIRD-PARTY-LICENSES.md`](THIRD-PARTY-LICENSES.md).
- When porting from acp-kernel, keep its notices: the in-source "Ported from
  acp-kernel" comment, the path list in `THIRD-PARTY-LICENSES.md` (under the
  post-v0.0.98 license when the change comes from v0.0.98 or later), and the
  acp-kernel / billion-context attribution with links in the README's Acknowledgements.
  That attribution is a license condition from v0.0.98 on, so never drop it.

## Prerequisites

- **Go 1.27+** (the `go` directive in [`go.mod`](go.mod)). The agent loop streams
  through `iter`, which landed in Go 1.23.
- No other toolchain is required. There is no Makefile and no code generation —
  everything is plain `go`.

Dependencies are intentionally few (`go.mod`): a PTY library and a terminal emulator
(for the interactive shell tools), `golang.org/x/net` (HTML parsing in WebFetch and
web_search), and `gopkg.in/yaml.v3` (skill frontmatter), all used by `tool` or `skill`.
`llm` is standard library only. Please keep the dependency footprint small.

## Build, test, and format

```bash
go build ./...     # compile everything (incl. examples and the CLI demo)
go vet ./...       # static checks
gofmt -l .         # list files that need formatting (should print nothing you touched)
go test ./...      # the full suite — offline, no API keys needed
```

Run all four before opening a pull request. The test suite is designed to run
**offline**: provider adapters are exercised over `httptest` SSE, the loop is driven
by a scripted provider through `harness.QueryDeps`, tools run in temp dirs, and the
MCP client talks over in-memory pipes. If a change needs the network to be tested, it
probably needs a seam instead.

Format any file you touch with `gofmt -w <file>` (or `gofmt -w .`). CI
(`.github/workflows/ci.yml`) runs three jobs on every pull request, and a failure in any of
them blocks a merge:

- the four checks above;
- the race detector, `go test -race -timeout 25m ./...`, which takes several minutes;
- `govulncheck`, for known vulnerabilities the code can reach.

`otel/` is a module of its own, so `./...` at the root does not include it. If you change
it or `harness.Tracer`, run the checks inside `otel/` too.

## Repository layout

```
agentcore/     Public entry point: Session, Options, Run, Resume
harness/       The agent loop: streaming, scheduling, recovery, gates
llm/           Message model, Provider interface, Anthropic/OpenAI/Responses adapters, error taxonomy
tool/          CoreTool contract, Registry, built-in tools, typed output, background-task Manager
permission/    The safety boundary: decisions, modes, the four-stage pipeline
compaction/    Built-in non-destructive context-window management
fold/          Opt-in model-driven compression core (pure library)
foldadapter/   Wires fold into a Session
hook/          Lifecycle hooks (ten hook points)
subagent/      Context-isolated child agents (the Agent tool)
coordinator/   Multi-agent coordination over subagents
mcp/           Model Context Protocol: stdio + in-process servers
plan/          Plan mode (read-only exploration → approval → implement)
memory/        File-backed long-term memory
skill/         SKILL.md instruction packages
transcript/    Append-only JSONL persistence + resume
corvidtest/    A scripted provider for tests without a model
otel/          OpenTelemetry adapter (a separate module)
cmd/agentcore/ A runnable CLI demo (not imported by the library)
examples/      Scenario wiring, end to end
docs/          Architecture and subsystem guides
docs_test.go   Checks the Markdown: links, anchors, cited paths, Mermaid, programs
```

Dependencies flow one way: `llm`, `permission` and `fold` import nothing else in the
tree, `agentcore` composes the core packages, and the add-ons (`subagent`,
`coordinator`, `mcp`, `hook`, `foldadapter`) are wired in through `agentcore.Options`.
See the package map in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md#2-package-map).

## Conventions

- **Code is the source of truth.** Docs cite package/file paths and must match the
  code; when they drift, fix the doc (or the code) in the same spirit. Every package
  opens with a doc comment that states its job — keep it accurate. `docs_test.go`
  fails on a broken relative link or anchor, a backticked repository path that does
  not exist, a Go comment pointing at a missing `docs/` file, and Mermaid ids that are
  keywords (`end`, or `loop` / `alt` / `note` … as a sequence participant) or
  unquoted labels containing brackets. It also compiles every Go block that starts with
  `package`, and keeps the README's program equal to `examples/quickstart/main.go`. It
  cannot check prose or shorter snippets, so symbols, defaults and counts still need a
  human eye.
- **The harness stays domain-neutral.** Corvid is an engine, not an application. It
  ships no preset system prompt and no scenario logic; those belong in `examples/` or
  in the host. Don't bake a use case into the core.
- **Tools fail closed.** A new tool defaults to not-read-only, not-concurrency-safe,
  approval-required (`tool.Build`). Opt into `ReadOnly` / `Concurrent` / permissive
  `Permissions` deliberately, and add a test that proves the boundary.
- **Context management is non-destructive.** History is retained in full; only the
  projection sent to the provider shrinks. Don't delete messages from the loop's
  history.
- **Streaming is an iterator.** Public entry points return `iter.Seq2[Event, error]`;
  cancellation is a `context.Context`. Side effects are injected through `QueryDeps`
  so they can be tested without a network.
- **Test what you add.** The suite already covers both adapters, the loop end to end,
  the permission matrix, compaction, hooks, subagents, and MCP. New behavior comes
  with new tests in the same style.

### Adding things

- **A tool.** Build it with `tool.Build(tool.Spec{...})`, give it a JSON-Schema input,
  and set the behavioral predicates only if it is genuinely read-only / concurrency-safe.
  See `examples/custom-llm` and the [tools guide](docs/guides/tools.md).
- **A provider format.** Implement `llm.Provider` (`Stream` + `Complete`) translating
  to and from the vendor-neutral content-block model, and classify failures into the
  `llm.Code` taxonomy at the adapter boundary.
- **A subsystem tool pack.** Follow the existing pattern: a package that exposes a
  constructor returning `CoreTool`s (`memory.Tools`, `plan.Tools`, `skill.Registry.Tool`,
  `subagent.NewTool`), wired in through `agentcore.Options`.

## Pull requests

- Keep each PR coherent and focused.
- Describe what changed and why; link the issue if there is one.
- Make sure `go build ./...`, `go vet ./...`, `gofmt -l .`, and `go test ./...` are
  clean for what you touched.
- Do not add automated authorship/attribution trailers to commits.
