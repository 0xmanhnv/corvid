// Package agentcore is the public entry point of the SDK. It aggregates the
// provider, tools, permission policy, and hooks into a stateful Session whose
// Prompt method streams the agent loop as a range-over-func iterator. The SDK
// injects no preset system prompt: the host controls it entirely via
// Options.SystemPrompt (design decision 1).
package agentcore

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"time"

	"github.com/0xmanhnv/corvid/compaction"
	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/memory"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/plan"
	"github.com/0xmanhnv/corvid/skill"
	"github.com/0xmanhnv/corvid/tool"
	"github.com/0xmanhnv/corvid/transcript"
)

// Options configures a Session (FR-07).
type Options struct {
	// Provider is the LLM backend (any Anthropic- or OpenAI-format endpoint, or
	// a custom implementation).
	Provider llm.Provider

	// SystemPrompt is the host-controlled system prompt, in segments. The SDK
	// injects nothing of its own. AppendSystemPrompt is added after it (e.g. for
	// SDK-managed dynamic context). DynamicBoundary marks the cacheable prefix.
	SystemPrompt       []string
	AppendSystemPrompt []string
	DynamicBoundary    int
	// Constraints are hard operator rules, set by the host/operator only. They
	// are rendered verbatim as one labelled block in the cached system prefix of
	// every request, ahead of the message history, and are never part of that
	// history — so compaction can neither summarize nor elide them. This is the
	// one channel for rules that must survive a context compaction word for word
	// (an operator's "never do X"); the model sees it on every turn, and so does
	// every subagent the session starts. Empty adds
	// nothing and leaves the prompt bytes unchanged.
	Constraints []string
	// ModelSettings are the session's prompt-cache lifetime, thinking mode and
	// reasoning effort (see llm.ModelSettings). Set them once: changing one
	// mid-session invalidates the cached conversation.
	ModelSettings llm.ModelSettings

	// Tools the agent may call. Defaults to tool.DefaultTools(), except with
	// Embedded, where nil means no tools.
	Tools []tool.CoreTool

	// Embedded is the profile for a host that links corvid as a library in an
	// unattended service (a platform's job worker, say) and wants the model to
	// reach only the tools the host registers. With Embedded:
	//
	//   - Tools nil means no tools: the built-in file, shell and search tools
	//     (tool.DefaultTools) are not added;
	//   - the background-task tools and their manager are not added
	//     (as with DisableBackgroundTasks);
	//   - bypassPermissions is never in effect: a session or plan mode that asks
	//     for it runs in dontAsk instead (deny what no rule allows), and
	//     NewSession reports it through OnWarn;
	//   - MaxTurns 0 means EmbeddedMaxTurns, not unlimited;
	//   - Policy is always permission.StrictPolicy(): every check corvid can
	//     run strict or compatible runs strict, and a looser Policy is
	//     ignored (OnWarn is told).
	//
	// Everything else is the host's explicit choice and stays available: tools
	// it passes in Tools (built-in ones included), deferred tools, web tools,
	// memory, skills, MCP. See docs/guides/embedding.md.
	Embedded bool

	// DeferredTools names tools whose schemas are withheld from the model (only
	// their names surface, e.g. via tool.RenderDeferredToolsBlock placed in the
	// system prompt). They stay callable through the auto-added ExecuteExtraTool
	// after discovery via SearchExtraTools. When non-empty the SDK auto-adds those
	// two access tools. Empty = classic behavior (all tool schemas sent).
	DeferredTools []string
	// ToolSources reports the outside sources of tools (MCP servers) that are
	// unavailable now; SearchExtraTools names those a search touched. Read at
	// every search. Nil: nothing is reported.
	ToolSources func() []tool.ToolSource
	// UnlockSet gates which deferred tools are currently callable via
	// ExecuteExtraTool. Nil + non-empty DeferredTools → the SDK seeds one with all
	// DeferredTools unlocked. Hosts doing skill-gated disclosure pass their own set
	// (seeded with the globally-available subset) and Add() to it when a skill loads.
	UnlockSet *tool.UnlockSet

	// Permission policy.
	CanUseTool      permission.CanUseTool
	AllowedTools    []string
	DisallowedTools []string
	PermissionMode  permission.Mode
	// Policy chooses between strict and compatible behaviour item by item
	// (shell sessions, memory writes, unknown hook decisions, the names hooks
	// see for deferred tools). The zero value is the documented defaults;
	// permission.StrictPolicy() and permission.CompatiblePolicy() are the
	// presets. NewSession reports every item not at its strict value through
	// OnWarn.
	Policy permission.Policy

	// Hooks is optional lifecycle instrumentation (Phase 3).
	Hooks harness.HookRunner
	// OnToolResult receives every tool's full result, including the host-only
	// tool.Result.Data (see harness.QueryInput.OnToolResult). Must be safe for
	// concurrent use.
	OnToolResult func(ctx context.Context, toolUseID, name string, input json.RawMessage, res tool.Result)
	// RewriteToolResult is the post-execute policy point (see
	// harness.QueryInput.RewriteToolResult). Must be safe for concurrent use.
	RewriteToolResult func(ctx context.Context, toolUseID, name string, input json.RawMessage, res tool.Result) tool.Rewrite

	// Compaction, when non-nil, enables automatic context-window management,
	// summarizing with the same Provider. Ignored when Compactor is set.
	Compaction *compaction.Config

	// Compactor lets the host take over context management entirely. Setting it
	// means "I manage the context myself": the built-in Compaction is IGNORED.
	// The two are mutually exclusive — the session holds a single compactor, so
	// they can never both run.
	//
	// A Compactor that also implements harness.ContextView builds the request
	// message array itself, replacing llm.MessagesForAPI.
	Compactor harness.Compactor

	// OnWarn, when set, receives configuration warnings raised while building the
	// session — misconfigurations the SDK works around rather than rejecting. The
	// SDK writes nothing to stdout/stderr on its own, so a host that wants to see
	// these must wire them somewhere (log.Printf, a structured logger, a test
	// buffer). Called synchronously during NewSession.
	OnWarn func(string)

	// Plan, when non-nil, enables plan mode (read-only exploration → approval →
	// implementation) with EnterPlanMode/ExitPlanMode tools.
	Plan *PlanOptions

	// Memory, when non-nil, enables persistent long-term memory with
	// RecallMemory/RecordMemory tools and optional auto-injection.
	Memory *MemoryOptions

	// Skills, when non-nil, exposes a Skill tool for invoking named procedures.
	Skills *skill.Registry

	// EnableWebFetch adds the network-facing WebFetch tool (permission-gated).
	EnableWebFetch bool
	// WebFetchProxy, when set, routes WebFetch requests through this http(s) proxy
	// URL (e.g. a recording/intercepting proxy). Empty = direct connection.
	WebFetchProxy string
	// WebFetchCACert is a path to a PEM CA cert WebFetch adds to the system trust
	// pool — verifies HTTPS through a MITM proxy without disabling TLS (preferred
	// over WebFetchInsecureTLS).
	WebFetchCACert string
	// WebFetchInsecureTLS skips TLS verification for WebFetch (curl -k). Blunt
	// fallback when no CA cert is available; prefer WebFetchCACert.
	WebFetchInsecureTLS bool
	// WebFetchAllowStaticAssets lets WebFetch fetch scripts, styles, source
	// maps, images, fonts and media by URL (tool.WebFetchConfig.AllowStaticAssets).
	// Default false: it refuses them.
	WebFetchAllowStaticAssets bool
	// EnableWebSearch adds the network-facing web_search tool (permission-gated).
	EnableWebSearch bool
	// WebSearchBackend selects the search backend: "ddgs" (DuckDuckGo, no key),
	// "brave-free" (Brave Search API), "tavily" (Tavily Search API), or
	// "deepseek" (DeepSeek's server-side search). Empty defaults to "ddgs".
	WebSearchBackend string
	// BraveSearchAPIKey authenticates the "brave-free" backend. Required only when
	// WebSearchBackend == "brave-free".
	BraveSearchAPIKey string
	// TavilySearchAPIKey authenticates the "tavily" backend. Required only when
	// WebSearchBackend == "tavily".
	TavilySearchAPIKey string
	// DeepSeekSearch* configure the "deepseek" backend, which has no search API
	// of its own: it spends one call on DeepSeek's Anthropic-format messages
	// endpoint per search (the web_search_20250305 server tool). BaseURL must be
	// the Anthropic-format root — DeepSeek's OpenAI-format endpoint rejects
	// server tools. All three are required when WebSearchBackend == "deepseek".
	DeepSeekSearchBaseURL string
	DeepSeekSearchAPIKey  string
	DeepSeekSearchModel   string
	// WebSearchProxy, when set, routes web_search requests through this http(s)
	// proxy URL — useful when the search endpoint is only reachable via a proxy.
	WebSearchProxy string
	// WebSearchCACert / WebSearchInsecureTLS mirror the WebFetch TLS options for
	// web_search when it runs through a MITM/recording proxy (prefer the CA cert).
	WebSearchCACert      string
	WebSearchInsecureTLS bool
	// Todos, when non-nil, adds the TodoWrite tool backed by this store, letting
	// the host observe the agent's plan/progress via Todos.List().
	Todos *tool.TodoStore
	// AskUser, when non-nil, adds the AskUserQuestion tool so the agent can pause
	// a long task to ask the user a structured multiple-choice question.
	AskUser tool.AskUserFunc

	// SystemReminderFunc, when set, is called before each Prompt and its return
	// value is included in the <system-reminder> the conversation carries. A text
	// that changed is added again; the earlier one stays where it was.
	// The SDK always injects today's date into the reminder regardless of whether
	// this is set. Return "" to include only the date.
	SystemReminderFunc func() string
	// WorkingFrame is rebuilt before every model call and appended to that
	// request only (see harness.QueryInput.WorkingFrame): host state that must
	// survive compaction and stay current within a Prompt.
	WorkingFrame func(ctx context.Context) string
	// Tracer receives spans for model calls and tool calls (see harness.Tracer).
	Tracer harness.Tracer

	MaxTurns int
	// MaxDuration bounds wall-clock run time, checked at the turn boundary (never
	// mid-stream), so a run ends cleanly rather than being aborted in flight (0 = off).
	MaxDuration time.Duration
	// FinalOutput, when set, requires every Prompt's final answer to be a JSON
	// document that satisfies a schema: an invalid answer is sent back for
	// repair a bounded number of times, and the run then ends with
	// harness.ReasonInvalidOutput. Nil = any final text completes the run.
	// See FinalOutput and docs/guides/embedding.md.
	FinalOutput *FinalOutput
	// Settlement, when set with a Prompt, runs a bounded wrap-up phase when a budget
	// (MaxTurns/MaxDuration) is hit — injecting the prompt and refusing calls to
	// DisabledTools — so a budget-terminated run can write down what it has. See
	// harness.Settlement.
	Settlement *harness.Settlement
	// StopCheck, when set, can end a run before any model call with a reason of
	// the host's (see harness.QueryInput.StopCheck).
	StopCheck func(ctx context.Context, st harness.RunState) *harness.StopRequest
	// Budget, when set, is a hard spending limit shared by every Prompt of the
	// session and every subagent they start (see harness.QueryInput.Budget and
	// harness.NewBudget).
	Budget harness.Budget
	// MaxTokens is the output cap of each request; 0 uses
	// ModelSettings.MaxOutputTokens, and the adapter's default when that is 0 too
	// (see harness.QueryInput.MaxTokens).
	MaxTokens      int
	Temperature    *float64
	MaxConcurrency int
	WorkingDir     string

	// ToolOutputDir, when set, makes oversized tool output spill to a file there
	// (full content preserved) and the tool return a head + pointer instead of
	// discarding the overflow (tool.Capture). MaxToolOutputChars caps the head
	// size fed to the model (0 = default 30000).
	ToolOutputDir      string
	MaxToolOutputChars int
	// SpillStore, when set, keeps oversized output instead of files in
	// ToolOutputDir (see tool.SpillStore).
	SpillStore tool.SpillStore
	// TaskOutputTailOnly makes a finished foreground command return only the
	// tail of its output, as before full output was kept (see
	// harness.QueryInput.TaskOutputTailOnly).
	TaskOutputTailOnly bool

	// BashEnv holds extra "KEY=VALUE" entries injected into the environment of
	// Bash subprocesses (foreground + background), overriding inherited values.
	// The agent's own process env is untouched. Used e.g. to route child-command
	// HTTP through a proxy and trust its CA.
	//
	// Empty does NOT mean "inherit unchanged": children always get the
	// non-interactive defaults for PAGER, GIT_PAGER, SYSTEMD_PAGER and
	// DEBIAN_FRONTEND, which override whatever the agent process inherited for
	// those keys. Name one here to take it back.
	BashEnv []string

	// ChildCredential, when set, runs every process this session's tools
	// start (Bash, background tasks, shell sessions, ripgrep) as this
	// identity instead of the process-wide tool.ChildProcess.Credential. A host
	// running several sessions at once gives each its own uid with it.
	ChildCredential *tool.Credential

	// Transcript, when non-nil, persists the conversation to an append-only
	// JSONL log so the session can be resumed (see Session.Resume). Subagents
	// write their own sidechain files under the same store.
	Transcript *transcript.Store
	// SessionID names the transcript file. Empty generates a fresh id (read it
	// back via Session.SessionID).
	SessionID string

	// TokenBudget, when > 0, lets the agent keep working (with budget nudges)
	// after it would otherwise stop, until ~90% of the output-token budget or
	// diminishing returns.
	TokenBudget int
	// EscalateMaxTokens retries a max_tokens truncation with a raised output cap
	// before falling back to resume-recovery.
	EscalateMaxTokens bool

	// DisableBackgroundTasks, when true, prevents the SDK from injecting the
	// background-task management tools (TaskOutput, TaskStop, TaskList, Monitor)
	// into this session's registry. Use for focused single-purpose agents (e.g.
	// goal decomposers, structured-output callers) that should only see the tools
	// explicitly provided in Options.Tools. The global AGENT_CORE_DISABLE_BACKGROUND_TASKS
	// env var disables them for every session; this field is the per-session equivalent.
	DisableBackgroundTasks bool

	// NonStreaming runs every model call as a single non-streaming request
	// (Provider.Complete) instead of a token stream. The host still receives the
	// same event sequence (text/thinking/tool_use/usage), just delivered when the
	// full response arrives rather than incrementally. Zero value = streaming.
	NonStreaming bool

	// Deps optionally overrides side-effect boundaries (testing/advanced use).
	Deps harness.QueryDeps
}

// FinalOutput is the shape a session's final answers must have.
type FinalOutput struct {
	// Schema is the JSON Schema of the answer. It must be a JSON object;
	// anything else makes the session unusable (Session.Err). The checked
	// keywords are those of tool inputs: type, required, properties, items and
	// enum. The schema is not shown to the model: say in the prompt what to
	// answer.
	Schema json.RawMessage
	// MaxRepairs is how many times an invalid answer is sent back to the model
	// with what is wrong, per Prompt: 0 means harness.DefaultOutputRepairs (1),
	// a negative value means none.
	MaxRepairs int
}

// PlanOptions configures plan mode.
type PlanOptions struct {
	// Approver decides whether a presented plan is accepted. Nil auto-approves.
	Approver plan.Approver
	// StartInPlanMode begins the session read-only (the agent must ExitPlanMode
	// to implement). If false, the agent enters plan mode itself via EnterPlanMode.
	StartInPlanMode bool
	// TargetMode is the permission mode after approval (default acceptEdits).
	TargetMode permission.Mode
}

// MemoryOptions configures long-term memory.
type MemoryOptions struct {
	Store *memory.Store
	// AutoInject appends the memories most relevant to each prompt to that
	// prompt's user message.
	AutoInject bool
	// MaxInject caps auto-injected memories (default 3).
	MaxInject int
	// IncludeIndexInPrompt adds the memory index to the system prompt.
	IncludeIndexInPrompt bool
}

// Session is a long-lived conversation. Call Prompt repeatedly; state
// (messages, usage) persists across calls (FR-07.1/2). Not safe for concurrent
// Prompt calls on the same Session.
type Session struct {
	opts      Options
	registry  *tool.Registry
	compactor harness.Compactor
	planCtrl  *plan.Controller
	messages  []llm.Message
	usage     llm.Usage // running total for the session (Usage)
	lastUsage llm.Usage // the most recent Prompt alone (LastUsage)

	sessionID string
	store     *transcript.Store
	writer    *transcript.Writer
	ledger    *transcript.Ledger // keyed tool-effect ledger (nil when persistence is off)
	tasks     *tool.Manager
	steer     *harness.SteerQueue // host steering channel; drained by the running loop
	unlock    *tool.UnlockSet     // deferred-tool call gate (nil when no deferred tools)

	finalOutput *harness.FinalOutput // Options.FinalOutput with its schema decoded
	err         error                // why the session cannot run (Err); nil when it can
}

// EmbeddedMaxTurns is the turn limit of an Embedded session that sets none.
const EmbeddedMaxTurns = 50

// embeddedMode wraps a session's permission mode so bypassPermissions is never
// in effect: it reads as dontAsk.
func embeddedMode(base permission.Mode, f func() permission.Mode) func() permission.Mode {
	return func() permission.Mode {
		m := base
		if f != nil {
			m = f()
		}
		if m == permission.ModeBypass {
			return permission.ModeDontAsk
		}
		return m
	}
}

// NewSession builds a Session, applying defaults. A configuration it cannot run
// with is reported by Session.Err (and OnWarn) rather than by a panic.
func NewSession(opts Options) *Session {
	tools := opts.Tools
	if tools == nil && !opts.Embedded {
		tools = tool.DefaultTools()
	}
	if opts.PermissionMode == "" {
		opts.PermissionMode = permission.ModeDefault
	}
	var embeddedWarnings []string
	if opts.Embedded {
		opts.DisableBackgroundTasks = true
		if opts.MaxTurns == 0 {
			opts.MaxTurns = EmbeddedMaxTurns
		}
		if opts.PermissionMode == permission.ModeBypass {
			opts.PermissionMode = permission.ModeDontAsk
			embeddedWarnings = append(embeddedWarnings, "Embedded: bypassPermissions is not available; the session runs in dontAsk")
		}
		if loose := opts.Policy.Loosened(); len(loose) > 0 && opts.Policy != (permission.Policy{}) {
			embeddedWarnings = append(embeddedWarnings, "Embedded: permission.Policy is always permission.StrictPolicy(); the looser settings given are ignored")
		}
		opts.Policy = permission.StrictPolicy()
		if opts.Plan != nil && opts.Plan.TargetMode == permission.ModeBypass {
			embeddedWarnings = append(embeddedWarnings, "Embedded: plan TargetMode bypassPermissions runs as dontAsk")
		}
	}
	s := &Session{opts: opts, steer: harness.NewSteerQueue()}
	for _, w := range embeddedWarnings {
		s.warn(w)
	}
	if opts.FinalOutput != nil {
		s.finalOutput, s.err = compileFinalOutput(opts.FinalOutput)
		if s.err != nil {
			s.warn(s.err.Error())
		}
	}
	for _, w := range opts.Policy.Loosened() {
		s.warn(w)
	}
	// Exactly one context manager. Compactor (host-supplied) wins over the
	// built-in Compaction: a session holds a single compactor, so the two can
	// never both run — which matters because they have incompatible contracts
	// (Compaction rewrites l.messages in place; a ContextView must not).
	if opts.Compactor != nil {
		if opts.Compaction != nil {
			s.warn("both Compactor and Compaction are set — Compaction is IGNORED. " +
				"They are mutually exclusive context managers; set only one.")
		}
		s.compactor = opts.Compactor
	} else if opts.Compaction != nil {
		s.compactor = compaction.New(*opts.Compaction, compaction.ProviderSummarizer(opts.Provider, opts.MaxTokens, opts.NonStreaming))
	}
	if opts.Plan != nil {
		start := opts.PermissionMode
		if opts.Plan.StartInPlanMode {
			start = permission.ModePlan
		}
		s.planCtrl = plan.NewController(start, opts.Plan.TargetMode)
		tools = append(tools, plan.Tools(s.planCtrl, opts.Plan.Approver)...)
	}
	if opts.Memory != nil && opts.Memory.Store != nil {
		tools = append(tools, memory.Tools(opts.Memory.Store)...)
	}
	if opts.Skills != nil {
		tools = append(tools, opts.Skills.Tool())
	}
	if opts.EnableWebFetch {
		tools = append(tools, tool.NewWebFetch(tool.WebFetchConfig{Proxy: opts.WebFetchProxy, CACert: opts.WebFetchCACert, InsecureTLS: opts.WebFetchInsecureTLS, AllowStaticAssets: opts.WebFetchAllowStaticAssets}))
	}
	if opts.EnableWebSearch {
		// A misconfigured backend (unknown name, or brave-free without a key)
		// drops the tool rather than failing the whole session — the rest of the
		// agent stays usable and the missing tool surfaces the misconfig.
		if ws, err := tool.NewWebSearch(tool.WebSearchConfig{Backend: opts.WebSearchBackend, BraveAPIKey: opts.BraveSearchAPIKey, TavilyAPIKey: opts.TavilySearchAPIKey, DeepSeekBaseURL: opts.DeepSeekSearchBaseURL, DeepSeekAPIKey: opts.DeepSeekSearchAPIKey, DeepSeekModel: opts.DeepSeekSearchModel, Proxy: opts.WebSearchProxy, CACert: opts.WebSearchCACert, InsecureTLS: opts.WebSearchInsecureTLS}); err == nil {
			tools = append(tools, ws)
		}
	}
	if opts.Todos != nil {
		tools = append(tools, opts.Todos.Tool())
	}
	if opts.AskUser != nil {
		tools = append(tools, tool.NewAskUserQuestion(opts.AskUser))
	}
	// A session id is always needed (it names the background-task temp dir, and
	// the transcript file when persistence is on).
	s.sessionID = opts.SessionID
	if s.sessionID == "" {
		s.sessionID = transcript.NewSessionID()
	}
	// Background task execution: a per-session manager plus the tools that read and
	// control it. Disabled by the global AGENT_CORE_DISABLE_BACKGROUND_TASKS env var
	// or by setting Options.DisableBackgroundTasks for this session only. On
	// linux every spawned task is also bounded by a per-task memory cap
	// (AGENT_CORE_TASK_MEM_CAP, defaulting to a share of the cgroup or host
	// memory budget) that kills the process group of a leaking command.
	if !tool.BackgroundTasksDisabled() && !opts.DisableBackgroundTasks {
		if mgr, err := tool.NewManager(s.sessionID); err == nil {
			s.tasks = mgr
			tools = append(tools, tool.NewTaskOutput(), tool.NewTaskStop(), tool.NewTaskList(), tool.NewMonitor())
		}
	}
	s.registry = tool.NewRegistry(tools...)
	// Deferred tools: withhold their schemas (harness filters by opts.DeferredTools)
	// but keep them callable via the two always-loaded access tools. Both close over
	// the registry (which already holds the deferred tools) and are added to it.
	if len(opts.DeferredTools) > 0 {
		s.unlock = opts.UnlockSet
		if s.unlock == nil {
			s.unlock = tool.NewUnlockSet(opts.DeferredTools...)
		}
		s.registry.Add(tool.NewSearchExtraToolsFor(s.registry, opts.DeferredTools, opts.ToolSources))
		s.registry.Add(tool.NewExecuteExtraToolFor(s.registry, s.unlock, opts.DeferredTools))
	}
	if opts.Transcript != nil {
		s.store = opts.Transcript
		s.writer = s.store.NewWriter(s.sessionID, "")
		s.ledger = s.store.NewLedger(s.sessionID)
	}
	return s
}

// compileFinalOutput decodes the schema of a FinalOutput. Each session gets its
// own copy, so sessions built from the same Options share nothing mutable.
func compileFinalOutput(fo *FinalOutput) (*harness.FinalOutput, error) {
	var schema map[string]any
	if err := json.Unmarshal(fo.Schema, &schema); err != nil || schema == nil {
		msg := "agentcore: FinalOutput.Schema must be a JSON object"
		if err != nil {
			return nil, llm.WrapError(llm.CodeInvalidConfig, msg, err)
		}
		return nil, llm.NewError(llm.CodeInvalidConfig, msg)
	}
	return &harness.FinalOutput{Schema: schema, MaxRepairs: fo.MaxRepairs}, nil
}

// Err reports a configuration the session cannot run with, such as a
// FinalOutput.Schema that is not a JSON object (llm.CodeInvalidConfig). A
// session with an error refuses every Prompt with it before any model call;
// nil means the session can run.
func (s *Session) Err() error { return s.err }

// Close releases session resources, killing any background tasks and removing
// their temporary output directory. Safe to call multiple times. Hosts running a
// long-lived Session should defer Close; Run does so automatically.
func (s *Session) Close() error {
	if s.tasks != nil {
		s.tasks.Cleanup()
		s.tasks = nil
	}
	return nil
}

// Messages returns the conversation history.
func (s *Session) Messages() []llm.Message { return s.messages }

// Usage returns the token usage of the whole session: the running total over
// every Prompt, and after Resume the usage the transcript recorded plus what
// has been spent since. Reset zeroes it. It counts this session's own model
// calls; what subagents spent is reported on each Terminal (SubagentUsage).
func (s *Session) Usage() llm.Usage { return s.usage }

// LastUsage returns the token usage of the most recent Prompt alone (the same
// figure as that prompt's Terminal.Usage). Zero before the first Prompt and
// after Resume or Reset.
func (s *Session) LastUsage() llm.Usage { return s.lastUsage }

// Reset clears the conversation.
func (s *Session) Reset() { s.messages = nil; s.usage = llm.Usage{}; s.lastUsage = llm.Usage{} }

// SessionID returns the transcript session id (empty if persistence is off).
func (s *Session) SessionID() string { return s.sessionID }

// UnlockSet returns the session's deferred-tool call gate (nil when no deferred
// tools). Hosts Add() to it to unlock skill-gated tools at runtime.
func (s *Session) UnlockSet() *tool.UnlockSet { return s.unlock }

// Enqueue injects a host/operator follow-up into the running Prompt: the loop
// drains it at its next step boundary and the model sees it next turn. A
// non-empty dedupeKey collapses repeats — the same steer enqueued twice is
// delivered once. Safe to call from another goroutine while Prompt runs; a steer
// enqueued between Prompts rides along at the start of the next one. Returns true
// when accepted.
func (s *Session) Enqueue(text, dedupeKey string) bool { return s.steer.Enqueue(text, dedupeKey) }

// FollowUp is like Enqueue but holds the message until the agent would otherwise
// stop (it ended a turn with no tool calls), nudging it to keep going rather than
// cutting into a step. Same dedupe rule as Enqueue.
func (s *Session) FollowUp(text, dedupeKey string) bool { return s.steer.FollowUp(text, dedupeKey) }

// StopAfter asks the running Prompt to end cleanly once the current model call /
// tool step finishes: it returns normally with the partial result
// (harness.ReasonStopAfter), not an error or a hard context cancel. A no-op when
// no Prompt is running; the request is consumed by the run it stops.
func (s *Session) StopAfter() { s.steer.StopAfter() }

// Resume reloads a prior conversation from the transcript store, rebuilding the
// message history and cumulative usage so the next Prompt continues it. Requires
// Options.Transcript to be set. Subsequent messages append to the same file.
//
// A transcript line that cannot be read (in practice the last one, when the
// process died while writing it) is skipped and reported through
// Options.OnWarn. If the conversation ends in tool calls with no recorded
// result, they are answered with a result saying the call was interrupted and
// may have run (see interruptedResults); that message is appended to the
// transcript too, so the file and the session stay in step.
func (s *Session) Resume(sessionID string) error {
	if s.store == nil {
		return llm.NewError(llm.CodeInvalidConfig, "agentcore: Resume requires Options.Transcript")
	}
	recs, skipped, err := s.store.LoadReport(s.store.MainPath(sessionID))
	if err != nil {
		return err
	}
	for _, k := range skipped {
		s.warn(k.String())
	}
	msgs, usage := transcript.Messages(recs)
	s.messages = msgs
	s.usage = usage
	s.lastUsage = llm.Usage{}
	s.sessionID = sessionID
	s.writer = s.store.ResumeWriter(sessionID, transcript.LastUUID(recs))
	s.ledger = s.store.NewLedger(sessionID)
	s.answerInterruptedTail()
	return nil
}

// Resume wording for an unfinished tool call, chosen by the tool's effect class.
const (
	// interruptedCallText is the default (and retry_safe) answer: the call may
	// have run, so check before repeating it. Unchanged from before the ledger.
	interruptedCallText = "Interrupted: the session stopped before a result for this call was recorded. " +
		"The call MAY have executed. Check the current state before repeating it."
	// startedCallText answers a keyed call the ledger saw start but not finish:
	// it is already started, so verify rather than blindly retry.
	startedCallText = "Interrupted: this keyed side-effecting call had already started when the session stopped, " +
		"but its result was never recorded. Treat it as already started — verify the current state before repeating it, do not blindly retry."
	// verifyCallText answers a verify-class call: it cannot be keyed, so its
	// effect must be checked before any repeat.
	verifyCallText = "Interrupted: this side-effecting call needs verification. The session stopped before its result was recorded; " +
		"check whether it took effect before deciding whether to repeat it."
	// askCallText answers an ask-class call: never repeat it automatically.
	askCallText = "Interrupted: this call must not be repeated automatically. The session stopped before its result was recorded; " +
		"confirm before running it again."
)

// openToolCalls returns the tool-use blocks at the end of msgs whose results
// were never recorded — an assistant turn whose tool calls are not all
// answered, with any partial results after it. It returns nil when the
// conversation ends cleanly.
func openToolCalls(msgs []llm.Message) []llm.ContentBlock {
	answered := map[string]bool{}
	i := len(msgs) - 1
	for ; i >= 0 && msgs[i].Role == llm.RoleUser && hasToolResults(msgs[i]); i-- {
		for _, b := range msgs[i].Content {
			if b.Type == llm.BlockToolResult {
				answered[b.ToolUseID] = true
			}
		}
	}
	if i < 0 || msgs[i].Role != llm.RoleAssistant {
		return nil
	}
	var open []llm.ContentBlock
	for _, u := range msgs[i].ToolUses() {
		if !answered[u.ID] {
			open = append(open, u)
		}
	}
	return open
}

// interruptedResults answers the open tool calls at the end of msgs with the
// default "may have executed, check first" result, and reports ok=false when
// the conversation ends cleanly.
//
// The calls are answered, not dropped: a tool whose result is missing may still
// have run, and a model that no longer sees the call would simply issue it
// again. The result tells it to check first. Appending the message also
// restores the pairing providers require (every tool call answered before the
// next turn). This is the ledger-free path; answerInterruptedTail consults the
// effect ledger to word keyed and verify calls more precisely.
func interruptedResults(msgs []llm.Message) (m llm.Message, ok bool) {
	open := openToolCalls(msgs)
	if len(open) == 0 {
		return m, false
	}
	m.Role = llm.RoleUser
	for _, u := range open {
		m.Content = append(m.Content, interruptedResult(u, interruptedCallText))
	}
	return m, true
}

// interruptedResult builds the default interrupted (error) result for an open
// call, carrying the interrupted code and the given text.
func interruptedResult(u llm.ContentBlock, text string) llm.ContentBlock {
	r := llm.ToolResultText(u.ID, text, true)
	r.ToolError = &llm.ToolError{Name: u.Name, Code: tool.CodeInterrupted}
	return r
}

// answerInterruptedTail closes an unfinished tool exchange at the end of the
// session's conversation, in memory and in the transcript. Each open call is
// answered by its tool's effect class: a keyed call the ledger recorded as
// finished gets its recorded result back (not re-run); a keyed call that only
// started, or a verify/ask call, gets a worded result telling the model to
// verify rather than blindly retry; everything else keeps the default
// "may have executed, check first" answer.
func (s *Session) answerInterruptedTail() {
	open := openToolCalls(s.messages)
	if len(open) == 0 {
		return
	}
	// Load the ledger once, only when there is an open call that could use it.
	var effects map[string]transcript.EffectRecord
	if s.store != nil {
		effects, _ = s.store.LoadEffects(s.sessionID)
	}
	m := llm.Message{Role: llm.RoleUser}
	for _, u := range open {
		m.Content = append(m.Content, s.answerInterruptedCall(u, effects))
	}
	s.messages = append(s.messages, m)
	if s.writer != nil {
		s.writer.RecordMessage(m, llm.Usage{})
	}
}

// answerInterruptedCall builds the tool_result for a single open call from its
// tool's effect class and the effect ledger.
func (s *Session) answerInterruptedCall(u llm.ContentBlock, effects map[string]transcript.EffectRecord) llm.ContentBlock {
	switch s.effectClass(u.Name) {
	case tool.EffectKeyed:
		rec, ok := s.effectOf(u, effects)
		switch {
		case ok && rec.Status == transcript.EffectFinished:
			// Finished: return the recorded result, so the call is not re-run.
			return recordedResult(u, rec)
		case ok: // started, not finished
			return interruptedResult(u, startedCallText)
		default: // no ledger record: no proof it ran — fall back to the default.
			return interruptedResult(u, interruptedCallText)
		}
	case tool.EffectVerify:
		return interruptedResult(u, verifyCallText)
	case tool.EffectAsk:
		return interruptedResult(u, askCallText)
	default: // retry_safe, undeclared, or unknown tool: today's behaviour.
		return interruptedResult(u, interruptedCallText)
	}
}

// effectOf finds the ledger record of an open call. The ledger keys a call by
// the input it was dispatched with; the transcript holds what the model wrote.
// So the input is repaired here as it was there. A permission callback or a
// hook may have changed it further: then only the call's id is left to go by.
// Some endpoints use an id twice, so a record found that way proves a start and
// never a finish.
func (s *Session) effectOf(u llm.ContentBlock, effects map[string]transcript.EffectRecord) (transcript.EffectRecord, bool) {
	if rec, ok := effects[tool.OperationKey(u.ID, u.Name, u.Input)]; ok {
		return rec, true
	}
	if t, ok := s.registry.Get(u.Name); ok {
		if in, _, err := tool.RepairFor(t, u.Input); err == nil {
			if rec, ok := effects[tool.OperationKey(u.ID, u.Name, in)]; ok {
				return rec, true
			}
		}
	}
	for _, rec := range effects {
		if u.ID != "" && rec.ToolUseID == u.ID && rec.Tool == u.Name {
			rec.Status = transcript.EffectStarted
			return rec, true
		}
	}
	return transcript.EffectRecord{}, false
}

// effectClass returns the effect class of the named tool in this session's
// registry, or the empty class when the registry or the tool is absent.
func (s *Session) effectClass(name string) tool.EffectClass {
	if s.registry == nil {
		return ""
	}
	t, ok := s.registry.Get(name)
	if !ok {
		return ""
	}
	return tool.EffectClassOf(t)
}

// recordedResult rebuilds the tool_result the ledger stored for a finished
// keyed call, so a resume returns it verbatim instead of re-running the tool.
func recordedResult(u llm.ContentBlock, rec transcript.EffectRecord) llm.ContentBlock {
	content := rec.Content
	if len(content) == 0 {
		content = []llm.ContentBlock{llm.TextBlock("(no output)")}
	}
	b := llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: u.ID, Content: content, IsError: rec.IsError}
	if rec.IsError && rec.Code != "" {
		b.ToolError = &llm.ToolError{Name: u.Name, Code: rec.Code}
	}
	return b
}

func hasToolResults(m llm.Message) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			return true
		}
	}
	return false
}

// buildSystemReminder assembles the <system-reminder> content. Today's date is
// always included; extra is appended when non-empty.
func buildSystemReminder(extra string) string {
	date := time.Now().Format("2006-01-02")
	var b strings.Builder
	b.WriteString("<system-reminder>\n# currentDate\nToday's date is ")
	b.WriteString(date)
	b.WriteString(".")
	if extra != "" {
		b.WriteString("\n")
		b.WriteString(extra)
	}
	b.WriteString("\n</system-reminder>")
	return b.String()
}

// warn reports a configuration warning to the host, if it asked for them.
func (s *Session) warn(msg string) {
	if s.opts.OnWarn != nil {
		s.opts.OnWarn("agentcore: " + msg)
	}
}

// system returns the system prompt of the next request and its cache
// boundary. The memory index, when included, is the last segment, and it
// changes every time a memory is saved: with no boundary of the host's, the
// boundary goes right before it, so the segments ahead of it stay cached
// across a save instead of being written again.
func (s *Session) system() (segments []string, boundary int) {
	out := append([]string(nil), s.opts.SystemPrompt...)
	out = append(out, s.opts.AppendSystemPrompt...)
	boundary = s.opts.DynamicBoundary
	// Operator constraints ride at the front of the system prompt so they land
	// in the static, cached prefix whatever boundary the host set: prepending
	// one segment means a host split shifts right by one. They are system text,
	// never a message, so compaction never touches them.
	if block := renderConstraints(s.opts.Constraints); block != "" {
		out = append([]string{block}, out...)
		if boundary > 0 {
			boundary++
		}
	}
	if s.opts.Memory != nil && s.opts.Memory.Store != nil && s.opts.Memory.IncludeIndexInPrompt {
		if boundary <= 0 {
			boundary = len(out)
		}
		out = append(out, s.opts.Memory.Store.SystemSegment())
	}
	return out, boundary
}

// constraintsPreamble labels the operator-constraints block and states that it
// is binding and survives compaction. The model reads it on every turn.
const constraintsPreamble = "The operator set the following constraints. They are binding, take precedence over any other instruction, and are never summarized, shortened, or dropped. Follow them exactly."

// renderConstraints builds the labelled operator-constraints block, one bullet
// per non-empty rule. No rules (nil, or all blank) returns "" and adds nothing.
func renderConstraints(rules []string) string {
	var b strings.Builder
	n := 0
	for _, r := range rules {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if n == 0 {
			b.WriteString("<operator-constraints>\n")
			b.WriteString(constraintsPreamble)
		}
		b.WriteString("\n- ")
		b.WriteString(r)
		n++
	}
	if n == 0 {
		return ""
	}
	b.WriteString("\n</operator-constraints>")
	return b.String()
}

// hookFirer is the optional host-fired subset of the hook system.
type hookFirer interface {
	FireSessionStart(context.Context)
	FireUserPromptSubmit(context.Context, string) string
}

// Prompt appends a user message and streams the agent loop to completion. The
// final event is KindResult; Session state is updated when the consumer reaches
// it (FR-07.3). A session with a configuration error (Err) yields only that
// error, before any model call, and leaves its state as it was.
func (s *Session) Prompt(ctx context.Context, input string) iter.Seq2[harness.Event, error] {
	if s.err != nil {
		err := s.err
		return func(yield func(harness.Event, error) bool) { yield(harness.Event{}, err) }
	}
	// Auto-inject memories relevant to this prompt (Phase 4).
	if s.opts.Memory != nil && s.opts.Memory.AutoInject && s.opts.Memory.Store != nil {
		max := s.opts.Memory.MaxInject
		if max <= 0 {
			max = 3
		}
		if mems := s.opts.Memory.Store.Relevant(input, max); len(mems) > 0 {
			input = input + "\n\n" + memory.RenderForInjection(mems, time.Now())
		}
	}

	// UserPromptSubmit hooks may inject additional context (FR-08.2).
	if hf, ok := s.opts.Hooks.(hookFirer); ok {
		if len(s.messages) == 0 {
			hf.FireSessionStart(ctx)
		}
		if extra := hf.FireUserPromptSubmit(ctx, input); extra != "" {
			input = input + "\n\n" + extra
		}
	}
	// Surface any background-task completions that landed since the previous turn
	// returned, before the new user message.
	if s.tasks != nil {
		if notes := s.tasks.DrainNotifications(); len(notes) > 0 {
			var b strings.Builder
			for i, n := range notes {
				if i > 0 {
					b.WriteString("\n")
				}
				b.WriteString(n.String())
			}
			nm := llm.UserText(b.String())
			s.messages = append(s.messages, nm)
			if s.writer != nil {
				s.writer.RecordMessage(nm, llm.Usage{})
			}
		}
	}
	var reminderExtra string
	if s.opts.SystemReminderFunc != nil {
		reminderExtra = s.opts.SystemReminderFunc()
	}
	reminder := buildSystemReminder(reminderExtra)
	userMsg := llm.UserText(input)
	// The reminder goes with the prompt, not in a message of its own: some
	// endpoints refuse two user messages in a row. The loop adds it again only if
	// a compaction drops it.
	if !harness.HoldsReminder(llm.MessagesForAPI(s.messages), reminder) {
		userMsg.Content = append(userMsg.Content, llm.TextBlock(reminder))
	}
	s.messages = append(s.messages, userMsg)
	if s.writer != nil {
		s.writer.RecordMessage(userMsg, llm.Usage{})
		ctx = transcript.WithSessionID(ctx, s.sessionID)
	}
	system, boundary := s.system()
	in := harness.QueryInput{
		Provider:           s.opts.Provider,
		System:             system,
		DynamicBoundary:    boundary,
		ModelSettings:      s.opts.ModelSettings,
		Constraints:        renderConstraints(s.opts.Constraints),
		Messages:           s.messages,
		SystemReminder:     reminder,
		WorkingFrame:       s.opts.WorkingFrame,
		Tracer:             s.opts.Tracer,
		Tools:              s.registry,
		DeferredTools:      s.opts.DeferredTools,
		MaxTokens:          s.opts.MaxTokens,
		Temperature:        s.opts.Temperature,
		MaxTurns:           s.opts.MaxTurns,
		MaxDuration:        s.opts.MaxDuration,
		Settlement:         s.opts.Settlement,
		StopCheck:          s.opts.StopCheck,
		Budget:             s.opts.Budget,
		MaxConcurrency:     s.opts.MaxConcurrency,
		WorkingDir:         s.opts.WorkingDir,
		Todos:              s.opts.Todos,
		ToolOutputDir:      s.opts.ToolOutputDir,
		MaxToolOutputChars: s.opts.MaxToolOutputChars,
		SpillStore:         s.opts.SpillStore,
		TaskOutputTailOnly: s.opts.TaskOutputTailOnly,
		Tasks:              s.tasks,
		Steer:              s.steer,
		BashEnv:            s.opts.BashEnv,
		ChildCredential:    s.opts.ChildCredential,
		PermissionMode:     s.opts.PermissionMode,
		Policy:             s.opts.Policy,
		Allowed:            s.opts.AllowedTools,
		Disallowed:         s.opts.DisallowedTools,
		CanUseTool:         s.opts.CanUseTool,
		Hooks:              s.opts.Hooks,
		OnToolResult:       s.opts.OnToolResult,
		RewriteToolResult:  s.opts.RewriteToolResult,
		Compactor:          s.compactor,
		TokenBudget:        s.opts.TokenBudget,
		EscalateMaxTokens:  s.opts.EscalateMaxTokens,
		NonStreaming:       s.opts.NonStreaming,
		FinalOutput:        s.finalOutput,
	}
	if s.writer != nil {
		in.Recorder = s.writer
	}
	if s.ledger != nil {
		in.Ledger = s.ledger
	}
	if s.planCtrl != nil {
		in.PermissionModeFunc = s.planCtrl.Mode
	}
	if s.opts.Embedded {
		in.PermissionModeFunc = embeddedMode(in.PermissionMode, in.PermissionModeFunc)
		in.PermissionMode = embeddedMode(in.PermissionMode, nil)()
	}
	// The session follows the loop however it ends. A caller that stops reading
	// early would otherwise leave s.messages before this prompt, out of step with
	// the transcript, and the next Prompt would resend a history without it.
	in.OnExit = func(t *harness.Terminal) {
		s.messages = t.Messages
		if t.Reason == harness.ReasonConsumerStopped {
			s.answerInterruptedTail()
		}
		s.usage.Add(t.Usage)
		s.lastUsage = t.Usage
	}
	inner := harness.Query(ctx, in, s.opts.Deps)
	return func(yield func(harness.Event, error) bool) {
		for ev, err := range inner {
			if !yield(ev, err) {
				return
			}
		}
	}
}

// Run is a one-shot convenience: it creates a Session, runs a single prompt to
// completion, and returns the assistant's final text (FR-07.4).
func Run(ctx context.Context, opts Options, input string) (string, error) {
	s := NewSession(opts)
	defer s.Close()
	var text string
	var rerr error
	for ev, err := range s.Prompt(ctx, input) {
		if err != nil {
			return "", err
		}
		if ev.Kind == harness.KindResult && ev.Terminal != nil {
			text = ev.Terminal.Text
			if ev.Terminal.Err != nil {
				rerr = ev.Terminal.Err
			}
		}
	}
	return text, rerr
}
