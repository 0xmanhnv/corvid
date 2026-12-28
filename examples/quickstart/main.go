// Example quickstart is the program in the README: an agent with one tool.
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
