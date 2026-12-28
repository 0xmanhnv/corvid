package otel

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// recordOne runs one span through the adapter against an in-memory recorder
// and returns the single ended span.
func recordOne(t *testing.T, name string, start, end map[string]any, callErr error) tracetest.SpanStub {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	_, done := New(tp).Start(context.Background(), name, start)
	done(callErr, end)

	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("got %d ended spans, want 1", len(spans))
	}
	return tracetest.SpanStubsFromReadOnlySpans(spans)[0]
}

func attrs(s tracetest.SpanStub) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(s.Attributes))
	for _, kv := range s.Attributes {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestModelCallSpan(t *testing.T) {
	span := recordOne(t, "model.call",
		map[string]any{"messages": 3, "tools": 7, "streaming": true},
		map[string]any{"input_tokens": 100, "output_tokens": 20,
			"cache_read_tokens": 10, "cache_write_tokens": 5, "stop_reason": "end_turn"},
		nil)

	if span.Name != "model.call" {
		t.Fatalf("name = %q", span.Name)
	}
	if span.Status.Code != codes.Ok {
		t.Fatalf("status = %v, want Ok", span.Status.Code)
	}

	a := attrs(span)
	// start attrs pass through under corvid.* (unmapped keys).
	if v := a["corvid.messages"]; v.AsInt64() != 3 {
		t.Errorf("messages = %v, want 3", v.AsInt64())
	}
	if v := a["corvid.tools"]; v.AsInt64() != 7 {
		t.Errorf("tools = %v, want 7", v.AsInt64())
	}
	if v := a["corvid.streaming"]; v.AsBool() != true {
		t.Errorf("streaming = %v, want true", v.AsBool())
	}
	// token counts map onto GenAI semantic-convention names.
	if v := a["gen_ai.usage.input_tokens"]; v.AsInt64() != 100 {
		t.Errorf("input_tokens = %v, want 100", v.AsInt64())
	}
	if v := a["gen_ai.usage.output_tokens"]; v.AsInt64() != 20 {
		t.Errorf("output_tokens = %v, want 20", v.AsInt64())
	}
	if v := a["corvid.cache_read_tokens"]; v.AsInt64() != 10 {
		t.Errorf("cache_read_tokens = %v, want 10", v.AsInt64())
	}
	if v := a["corvid.cache_write_tokens"]; v.AsInt64() != 5 {
		t.Errorf("cache_write_tokens = %v, want 5", v.AsInt64())
	}
	if v := a["gen_ai.response.finish_reasons"]; v.AsString() != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn", v.AsString())
	}
}

func TestToolCallSpanError(t *testing.T) {
	wantErr := errors.New("boom")
	span := recordOne(t, "tool.call",
		map[string]any{"tool": "http_get", "tool_use_id": "tu_42"},
		map[string]any{"is_error": true},
		wantErr)

	if span.Name != "tool.call" {
		t.Fatalf("name = %q", span.Name)
	}
	if span.Status.Code != codes.Error {
		t.Fatalf("status = %v, want Error", span.Status.Code)
	}
	if span.Status.Description != "boom" {
		t.Errorf("status desc = %q, want boom", span.Status.Description)
	}

	a := attrs(span)
	if v := a["gen_ai.tool.name"]; v.AsString() != "http_get" {
		t.Errorf("tool = %q, want http_get", v.AsString())
	}
	if v := a["gen_ai.tool.call.id"]; v.AsString() != "tu_42" {
		t.Errorf("tool_use_id = %q, want tu_42", v.AsString())
	}
	if v := a["corvid.is_error"]; v.AsBool() != true {
		t.Errorf("is_error = %v, want true", v.AsBool())
	}

	// the error must be recorded as a span event too.
	if len(span.Events) == 0 {
		t.Errorf("expected a recorded error event")
	}
}

// int64 and uint64 counts must land as ints, not stringified.
func TestNumericTypesFaithful(t *testing.T) {
	span := recordOne(t, "model.call",
		map[string]any{"input_tokens": int64(999), "output_tokens": uint64(7)},
		nil, nil)
	a := attrs(span)
	if v := a["gen_ai.usage.input_tokens"]; v.Type() != attribute.INT64 || v.AsInt64() != 999 {
		t.Errorf("input_tokens = %v (%v), want int64 999", v.AsInt64(), v.Type())
	}
	if v := a["gen_ai.usage.output_tokens"]; v.Type() != attribute.INT64 || v.AsInt64() != 7 {
		t.Errorf("output_tokens = %v (%v), want int64 7", v.AsInt64(), v.Type())
	}
}
