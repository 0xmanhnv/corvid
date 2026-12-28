package tool

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0xmanhnv/corvid/permission"
)

func TestOperationKeyCanonicalizesInput(t *testing.T) {
	// The same operation written with its object keys in a different order, and
	// with different whitespace, must share a key.
	a := OperationKey("u1", "Deploy", json.RawMessage(`{"env":"prod","service":"api"}`))
	b := OperationKey("u1", "Deploy", json.RawMessage(`{ "service":"api",  "env":"prod" }`))
	if a != b {
		t.Fatalf("key order / whitespace changed the key: %s vs %s", a, b)
	}
	// A different value is a different operation.
	if c := OperationKey("u1", "Deploy", json.RawMessage(`{"env":"staging","service":"api"}`)); c == a {
		t.Fatal("different input produced the same key")
	}
	// A different tool with the same input is a different operation.
	if c := OperationKey("u1", "Rollback", json.RawMessage(`{"env":"prod","service":"api"}`)); c == a {
		t.Fatal("different tool produced the same key")
	}
	// Array order is significant.
	if OperationKey("u2", "Deploy", json.RawMessage(`{"env":"prod","service":"api"}`)) == a {
		t.Fatal("a second call with the same input shares the first one's key")
	}
	if OperationKey("u1", "X", json.RawMessage(`{"a":[1,2]}`)) == OperationKey("u1", "X", json.RawMessage(`{"a":[2,1]}`)) {
		t.Fatal("array order should change the key")
	}
	// Non-JSON input is keyed by its raw bytes without panicking.
	if OperationKey("u1", "X", json.RawMessage(`not json`)) == OperationKey("u1", "X", json.RawMessage(`also not`)) {
		t.Fatal("distinct non-JSON inputs collided")
	}
}

func TestEffectClassOf(t *testing.T) {
	keyed := Build(Spec{Name: "K", Schema: map[string]any{"type": "object"}, Effect: EffectKeyed,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(context.Context, json.RawMessage, *ToolContext) (Result, error) { return Text("ok"), nil }})
	if got := EffectClassOf(keyed); got != EffectKeyed {
		t.Fatalf("EffectClassOf = %q, want keyed", got)
	}
	// A tool that declares nothing reports the empty class (today's behaviour).
	plain := Build(Spec{Name: "P", Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *ToolContext) (Result, error) { return Text("ok"), nil }})
	if got := EffectClassOf(plain); got != "" {
		t.Fatalf("EffectClassOf of an undeclared tool = %q, want empty", got)
	}
	// The read-only built-ins are retry_safe.
	if got := EffectClassOf(NewRead()); got != EffectRetrySafe {
		t.Fatalf("Read effect class = %q, want retry_safe", got)
	}
	// Bash is deliberately left undeclared.
	if got := EffectClassOf(NewBash()); got != "" {
		t.Fatalf("Bash effect class = %q, want empty (unchanged)", got)
	}
}
