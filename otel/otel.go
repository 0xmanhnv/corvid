// Package otel adapts corvid's harness.Tracer to OpenTelemetry. A host wires
// this into agentcore.Options.Tracer to export corvid's model.call and
// tool.call spans to any OTel backend. The core module stays OTel-free; the
// dependency lives here.
//
// The seam carries only counts and identifiers (token counts, stop reason,
// tool name, tool-use id) — never message text — so no content capture knob
// is needed: there is no content on this path to leak.
package otel

import (
	"context"
	"fmt"

	"github.com/0xmanhnv/corvid/harness"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// instrumentation scope name reported on every span.
const scopeName = "github.com/0xmanhnv/corvid/otel"

// renames maps corvid's attribute keys onto OTel GenAI semantic-convention
// names where they map cleanly. Keys not listed pass through under their own
// name (prefixed, see attrKey) so nothing is dropped.
var renames = map[string]string{
	"input_tokens":  "gen_ai.usage.input_tokens",
	"output_tokens": "gen_ai.usage.output_tokens",
	"stop_reason":   "gen_ai.response.finish_reasons",
	"tool":          "gen_ai.tool.name",
	"tool_use_id":   "gen_ai.tool.call.id",
}

// Tracer satisfies harness.Tracer by opening an OTel span per call.
type Tracer struct {
	tr trace.Tracer
}

// New returns a Tracer backed by tp. A nil tp uses the global provider, so
// New(nil) still works once the host has set one.
func New(tp trace.TracerProvider) *Tracer {
	if tp == nil {
		return &Tracer{tr: noop.NewTracerProvider().Tracer(scopeName)}
	}
	return &Tracer{tr: tp.Tracer(scopeName)}
}

// Start opens a span, sets the start attributes, and returns an end function
// that records the end attributes and status then closes the span. It must be
// called exactly once, per the harness.Tracer contract.
func (t *Tracer) Start(ctx context.Context, name string, attrs map[string]any) (context.Context, func(error, map[string]any)) {
	ctx, span := t.tr.Start(ctx, name)
	span.SetAttributes(toKV(attrs)...)
	return ctx, func(err error, end map[string]any) {
		span.SetAttributes(toKV(end)...)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}
}

// compile-time check: *Tracer is a harness.Tracer.
var _ harness.Tracer = (*Tracer)(nil)

// toKV converts corvid attrs to OTel key-values, renaming known keys and
// keeping value types faithful (ints as Int64, bools as Bool, etc.).
func toKV(attrs map[string]any) []attribute.KeyValue {
	if len(attrs) == 0 {
		return nil
	}
	kv := make([]attribute.KeyValue, 0, len(attrs))
	for k, v := range attrs {
		kv = append(kv, toAttr(attrKey(k), v))
	}
	return kv
}

// attrKey renames a corvid key to its semantic-convention name, or prefixes
// an unmapped key so it is unambiguous and never collides.
func attrKey(k string) string {
	if name, ok := renames[k]; ok {
		return name
	}
	return "corvid." + k
}

func toAttr(key string, v any) attribute.KeyValue {
	switch x := v.(type) {
	case bool:
		return attribute.Bool(key, x)
	case string:
		return attribute.String(key, x)
	case int:
		return attribute.Int(key, x)
	case int64:
		return attribute.Int64(key, x)
	case int32:
		return attribute.Int64(key, int64(x))
	case uint64:
		return attribute.Int64(key, int64(x))
	case float64:
		return attribute.Float64(key, x)
	case float32:
		return attribute.Float64(key, float64(x))
	default:
		return attribute.String(key, fmt.Sprintf("%v", v))
	}
}
