package tool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// EffectClass tells the harness how a side-effecting tool call must be treated
// when a run is resumed after being cut off before the call's result was
// recorded. The default — a tool that declares nothing — is the empty class,
// which keeps today's behaviour exactly: the call is answered as "may have
// executed, check first" and the model decides.
//
// Only keyed calls use the effect ledger. retry_safe, ask and the empty class
// carry no ledger and change nothing about how a call runs; they only pick the
// wording a resume uses to answer an unfinished call.
type EffectClass string

const (
	// EffectRetrySafe marks an idempotent or read-only tool: re-running it on
	// resume is harmless. Resume answers it exactly as the empty class does
	// (today's behaviour); the declaration is documentation of intent.
	EffectRetrySafe EffectClass = "retry_safe"
	// EffectKeyed marks a side-effecting tool whose work is safe to skip when it
	// is already done. The harness keys each call (OperationKey) and writes a
	// ledger start record before dispatch and a finish record after. On resume a
	// finished keyed call is NOT re-run — its recorded result is returned — and a
	// call with only a start record is reported as already started, verify.
	EffectKeyed EffectClass = "keyed"
	// EffectVerify marks a side-effecting tool that cannot be keyed. On resume an
	// unfinished call is reported as needing verification rather than retried.
	EffectVerify EffectClass = "verify"
	// EffectAsk marks a tool that must never auto-repeat: on resume an unfinished
	// call is surfaced for the operator to decide, not retried.
	EffectAsk EffectClass = "ask"
)

// effectClassed is the optional capability a tool declares its effect class
// through. Discovered by assertion, not added to CoreTool, so hosts that
// implement that public interface are unaffected (same pattern as
// AcceptsRawInput).
type effectClassed interface{ EffectClass() EffectClass }

// EffectClassOf returns a tool's declared effect class, or the empty class when
// it declares none. The empty class preserves today's resume behaviour.
func EffectClassOf(t CoreTool) EffectClass {
	if e, ok := t.(effectClassed); ok {
		return e.EffectClass()
	}
	return ""
}

// OperationKey derives the stable operation key of a tool call from the tool
// name and its canonicalized input. The harness — not the model — computes it,
// so the key depends only on what the tool was asked to do.
//
// Canonicalization: the input is parsed as JSON and re-serialized, which sorts
// every object's keys (recursively), drops insignificant whitespace, and
// normalizes number and string encodings. Array order is preserved — it is
// significant. Input that is not valid JSON is keyed by its raw bytes. The key
// is sha256(name + 0x00 + canonical-input), hex-encoded, so two calls that ask
// for the same operation with differently-formatted-but-equal arguments share a
// key, and different operations do not collide.
func OperationKey(name string, input json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(canonicalInput(input))
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalInput returns a stable byte form of a tool input: re-marshalled JSON
// (sorted object keys, no insignificant whitespace), or the raw bytes when the
// input is not valid JSON.
func canonicalInput(input json.RawMessage) []byte {
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return input
	}
	// json.Marshal sorts map[string]any keys and recurses, so the output is
	// independent of the order the model happened to emit object fields in.
	b, err := json.Marshal(v)
	if err != nil {
		return input
	}
	return b
}
