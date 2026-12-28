// Example security-audit retargets the same core to a read-only security
// reviewer that delegates focused checks to a subagent. It demonstrates: a
// non-coding system prompt, a permission mode that never asks and allows only
// reading, and the Agent (subagent) tool wired alongside the core read tools.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/0xmanhnv/corvid/agentcore"
	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/subagent"
	"github.com/0xmanhnv/corvid/tool"
)

func main() {
	model := envOr("AGENT_MODEL", "gpt-4o")
	prov, err := llm.NewProvider(llm.Config{Format: llm.FormatOpenAI, Model: model})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	wd, _ := os.Getwd()

	// Read-only core tools for the auditor.
	readTools := []tool.CoreTool{tool.NewRead(), tool.NewGlob(), tool.NewGrep()}
	parent := tool.NewRegistry(readTools...)

	// A subagent specialized in tracing a single finding to its source.
	agentTool := subagent.NewTool(subagent.Config{
		Provider:    prov,
		ParentTools: parent,
		Agents: map[string]subagent.Definition{
			"tracer": {
				Description:    "traces a vulnerability candidate to its exact source location",
				Prompt:         []string{"You trace a single security finding to the precise file and line. Use Read/Grep/Glob only. Report file:line and a one-line justification."},
				Tools:          []string{tool.ReadName, tool.GrepName, tool.GlobName},
				PermissionMode: permission.ModePlan,
				MaxTurns:       12,
			},
		},
	})

	sess := agentcore.NewSession(agentcore.Options{
		Provider: prov,
		SystemPrompt: []string{
			"You are a security auditor. Review the codebase for injection, hardcoded secrets, unsafe deserialization, and authz gaps. You may only read — never modify. Delegate pin-pointing a finding to the `tracer` subagent. Produce a concise findings list with file:line references.",
		},
		Tools: append(readTools, agentTool),
		// Never prompt: read-only tools run, everything else is denied except the
		// Agent tool. Plan mode would deny Agent too, since it is not read-only.
		PermissionMode: permission.ModeDontAsk,
		AllowedTools:   []string{subagent.ToolName},
		WorkingDir:     wd,
		MaxTurns:       40,
	})

	for ev, err := range sess.Prompt(context.Background(), "Audit this repository for security issues.") {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		switch ev.Kind {
		case harness.KindText:
			fmt.Print(ev.Text)
		case harness.KindResult:
			if ev.Terminal.Err != nil {
				fmt.Fprintln(os.Stderr, "error:", ev.Terminal.Err)
				os.Exit(1)
			}
		}
	}
	fmt.Println()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
