# Get started

You will build a small agent that looks up orders and cancels them, one step at a time.
At the end it asks before it changes anything, remembers the conversation, stops at the
limits you set, and has a test that needs no model.

You need Go 1.27 or newer and an API key for a model. The steps show the lines that
change; [the whole program](#the-whole-program) is at the end.

## 1. Run an agent with one tool

Make a module and add Corvid:

```bash
mkdir orders && cd orders
go mod init orders
go get github.com/0xmanhnv/corvid
```

Copy the program from the [README](../README.md#quick-start) into a file called main.go and run it:

```console
$ export ANTHROPIC_API_KEY=... AGENT_MODEL=...
$ go run .
[order_status {"order_id":"1042"}]
Order 1042 has shipped and arrives on Friday.
```

For a model that speaks the OpenAI format, set `Format: llm.FormatOpenAI` and
`OPENAI_API_KEY`. [Models](guides/models.md) covers other endpoints.

What happened:

1. `Prompt` sent your question, the system prompt and the tool's schema to the model.
2. The model asked for `order_status`. Corvid checked the arguments against the schema,
   checked permission, and ran your function.
3. The result went back to the model, which answered. It asked for no more tools, so the
   run ended.

The loop you range over gets each of these as an event. The last one is always
`KindResult`. **Look at `ev.Terminal.Err` there**: a wrong API key or a provider that is
down arrives in that field, not in the `err` of the `range`.

## 2. Add a tool that changes something

`order_status` is marked `ReadOnly`, so it runs without asking. This one is not:

```go
var cancelOrder = tool.Build(tool.Spec{
	Name:        "cancel_order",
	Description: "Cancels an order. This cannot be undone.",
	Schema:      orderSchema,
	Run: func(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
		id, err := orderID(input)
		if err != nil {
			return tool.Result{}, err
		}
		if _, ok := orders[id]; !ok {
			return tool.Errorf("there is no order " + id), nil
		}
		orders[id] = "cancelled"
		return tool.Text("order " + id + " is cancelled"), nil
	},
})
```

Add it to `Tools`, ask the agent to cancel order 1042, and it will tell you that it is not
allowed to. A tool that says nothing about itself is treated as one that changes things,
and a change nobody can approve is denied. The model gets the refusal as the result of its
call, so it can explain or try another way.

`tool.Errorf` reports a failure the model should read. Its argument is plain text, not a
format string.

## 3. Ask a person

Give the session a function that decides:

```go
func ask(_ context.Context, name string, input json.RawMessage, _ permission.Context) permission.Decision {
	fmt.Printf("\nallow %s %s? [y/N] ", name, input)
	if stdin.Scan() && strings.EqualFold(strings.TrimSpace(stdin.Text()), "y") {
		return permission.Allowed()
	}
	return permission.Denied("the user said no")
}
```

Set it as `CanUseTool` in the options. It is called only for calls that need approval, so
looking up an order still does not ask. In a program with no person watching, use rules
instead: `AllowedTools: []string{"cancel_order"}`. [Permissions](guides/permissions.md)
has the rules and the modes.

## 4. Keep the conversation going

A session remembers. Call `Prompt` again on the same session and the model sees what was
said before:

```go
for fmt.Print("> "); stdin.Scan(); fmt.Print("> ") {
	if err := turn(ctx, session, stdin.Text()); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
}
```

Now "cancel it" works after a question about order 1042. An error ends the turn, not the
session: the conversation up to that point is kept.

The memory lasts as long as the process. To continue after a restart, store a transcript:
[Sessions](guides/sessions.md). For conversations longer than the model's context window,
turn on [compaction](guides/compaction.md).

## 5. Set limits

By default a run goes on until the model is done. Give it a ceiling:

```go
opts.MaxTurns = 20                 // rounds of tool calls
opts.MaxDuration = 2 * time.Minute // wall-clock time
```

A run that hits a limit is not an error: `Terminal.Err` is nil and `Terminal.Reason` says
what happened. So check both:

```go
if ev.Terminal.Err != nil {
	return ev.Terminal.Err
}
if ev.Terminal.Reason != harness.ReasonCompleted {
	fmt.Printf("(stopped early: %s)\n", ev.Terminal.Reason)
}
```

The [agent loop guide](guides/agent-loop.md#termination-reasons) lists every reason, and
[a hard spending limit](guides/agent-loop.md#a-hard-spending-limit) shows a cap in money.

## 6. Test it without a model

`corvidtest` has a provider that follows a script. The agent around it is real: the same
session, tools and permission checks. Put this in main_test.go:

```go
package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0xmanhnv/corvid/corvidtest"
	"github.com/0xmanhnv/corvid/permission"
)

func TestCancelNeedsApproval(t *testing.T) {
	model := corvidtest.NewProvider(
		corvidtest.ToolTurn("call1", "cancel_order", `{"order_id":"1042"}`),
		corvidtest.TextTurn("I was not allowed to cancel it."),
	)
	asked := false
	refuse := func(context.Context, string, json.RawMessage, permission.Context) permission.Decision {
		asked = true
		return permission.Denied("no")
	}

	session := newSession(model, refuse)
	defer session.Close()
	if err := turn(context.Background(), session, "Cancel order 1042"); err != nil {
		t.Fatal(err)
	}

	if !asked {
		t.Error("the agent did not ask before cancelling")
	}
	if orders["1042"] == "cancelled" {
		t.Error("the order was cancelled without approval")
	}
}
```

```console
$ go test .
ok  	orders	0.012s
```

[Testing](guides/testing.md) shows how to check what was sent to the model and how to
make a call fail.

## The whole program

This is main.go with all the steps in it:

```go
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/0xmanhnv/corvid/agentcore"
	"github.com/0xmanhnv/corvid/harness"
	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// orders stands in for your database.
var orders = map[string]string{"1042": "shipped, arrives on Friday", "1043": "being packed"}

var stdin = bufio.NewScanner(os.Stdin)

var orderSchema = map[string]any{
	"type":       "object",
	"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
	"required":   []any{"order_id"},
}

func orderID(input json.RawMessage) (string, error) {
	var in struct {
		OrderID string `json:"order_id"`
	}
	err := json.Unmarshal(input, &in)
	return in.OrderID, err
}

var orderStatus = tool.Build(tool.Spec{
	Name:        "order_status",
	Description: "Returns the status of an order.",
	Schema:      orderSchema,
	ReadOnly:    func(json.RawMessage) bool { return true }, // reads only: runs without asking
	Run: func(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
		id, err := orderID(input)
		if err != nil {
			return tool.Result{}, err
		}
		status, ok := orders[id]
		if !ok {
			return tool.Errorf("there is no order " + id), nil
		}
		return tool.Text("order " + id + ": " + status), nil
	},
})

var cancelOrder = tool.Build(tool.Spec{
	Name:        "cancel_order",
	Description: "Cancels an order. This cannot be undone.",
	Schema:      orderSchema,
	Run: func(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
		id, err := orderID(input)
		if err != nil {
			return tool.Result{}, err
		}
		if _, ok := orders[id]; !ok {
			return tool.Errorf("there is no order " + id), nil
		}
		orders[id] = "cancelled"
		return tool.Text("order " + id + " is cancelled"), nil
	},
})

func newSession(provider llm.Provider, approve permission.CanUseTool) *agentcore.Session {
	return agentcore.NewSession(agentcore.Options{
		Provider:     provider,
		SystemPrompt: []string{"You help customers with their orders. Look orders up, never guess."},
		Tools:        []tool.CoreTool{orderStatus, cancelOrder},
		CanUseTool:   approve,
		MaxTurns:     20,
		MaxDuration:  2 * time.Minute,
	})
}

// ask is called for every call that needs approval.
func ask(_ context.Context, name string, input json.RawMessage, _ permission.Context) permission.Decision {
	fmt.Printf("\nallow %s %s? [y/N] ", name, input)
	if stdin.Scan() && strings.EqualFold(strings.TrimSpace(stdin.Text()), "y") {
		return permission.Allowed()
	}
	return permission.Denied("the user said no")
}

// turn sends one message and prints the answer as it arrives.
func turn(ctx context.Context, session *agentcore.Session, text string) error {
	for ev, err := range session.Prompt(ctx, text) {
		if err != nil {
			return err
		}
		switch ev.Kind {
		case harness.KindToolUse:
			fmt.Printf("[%s %s]\n", ev.ToolUse.Name, ev.ToolUse.Input)
		case harness.KindText:
			fmt.Print(ev.Text)
		case harness.KindResult: // always the last event
			fmt.Println()
			if ev.Terminal.Err != nil {
				return ev.Terminal.Err
			}
			if ev.Terminal.Reason != harness.ReasonCompleted {
				fmt.Printf("(stopped early: %s)\n", ev.Terminal.Reason)
			}
		}
	}
	return nil
}

func main() {
	provider, err := llm.NewProvider(llm.Config{
		Format: llm.FormatAnthropic, // or llm.FormatOpenAI
		Model:  os.Getenv("AGENT_MODEL"),
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	session := newSession(provider, ask)
	defer session.Close()

	for fmt.Print("> "); stdin.Scan(); fmt.Print("> ") {
		if err := turn(ctx, session, stdin.Text()); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
	}
}
```

## Where to go next

- [Recipes](recipes.md): short answers to "how do I ...", and what to check when
  something goes wrong.
- [Tools](guides/tools.md): the built-in file and shell tools, typed output, large
  catalogs.
- [Examples](../examples/README.md): a coding agent, an auditor, plan mode, a coordinator.
- [Embedding](guides/embedding.md): the strict profile for a service with no person
  watching.
