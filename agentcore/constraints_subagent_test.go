package agentcore

import (
	"context"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/corvidtest"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/subagent"
	"github.com/0xmanhnv/corvid/tool"
)

// An operator's rule holds for the agents a session starts, and for the agents
// those start: each is sent the rule once, ahead of its own prompt.
func TestConstraintsReachSubagents(t *testing.T) {
	const rule = "never delete customer data"
	leaf := corvidtest.NewProvider(corvidtest.TextTurn("leaf done"))
	inner := subagent.NewTool(subagent.Config{Provider: leaf, ParentTools: tool.NewRegistry(),
		Agents: map[string]subagent.Definition{"leaf": {Prompt: []string{"You are the leaf."}}}})
	mid := corvidtest.NewProvider(
		corvidtest.ToolTurn("m1", "Agent", `{"agent_type":"leaf","prompt":"go"}`), corvidtest.TextTurn("mid done"))
	outer := subagent.NewTool(subagent.Config{Provider: mid, ParentTools: tool.NewRegistry(inner),
		Agents: map[string]subagent.Definition{"mid": {Prompt: []string{"You are the middle."}, Tools: []string{"Agent"}}}})
	top := corvidtest.NewProvider(
		corvidtest.ToolTurn("t1", "Agent", `{"agent_type":"mid","prompt":"go"}`), corvidtest.TextTurn("done"))
	s := NewSession(Options{Provider: top, SystemPrompt: []string{"You lead."}, Constraints: []string{rule},
		PermissionMode: permission.ModeBypass, Tools: []tool.CoreTool{outer}, DisableBackgroundTasks: true})
	defer s.Close()
	for _, err := range s.Prompt(context.Background(), "start") {
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, p := range map[string]*corvidtest.Provider{"leaf": leaf, "mid": mid, "top": top} {
		if p.Calls() == 0 {
			t.Fatalf("%s was never asked", name)
		}
		for _, r := range p.Requests() {
			sys := strings.Join(r.System, "\n")
			if strings.Count(sys, rule) != 1 || !strings.HasPrefix(sys, "<operator-constraints>") {
				t.Fatalf("%s was sent the system prompt %q", name, sys)
			}
		}
	}
}
