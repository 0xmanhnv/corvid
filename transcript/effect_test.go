package transcript

import (
	"os"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
)

func TestLedgerFoldsToLatestPerKey(t *testing.T) {
	store := NewStore(t.TempDir())
	l := store.NewLedger("sess")
	l.StartEffect("k1", "Deploy", "u1")
	l.FinishEffect("k1", "Deploy", "u1", []llm.ContentBlock{llm.TextBlock("deployed")}, false, "")
	l.StartEffect("k2", "Deploy", "u2") // started, never finished
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}

	effects, err := store.LoadEffects("sess")
	if err != nil {
		t.Fatal(err)
	}
	if got := effects["k1"]; got.Status != EffectFinished || got.Content[0].Text != "deployed" {
		t.Fatalf("k1 = %+v, want finished with the recorded result", got)
	}
	if got := effects["k2"]; got.Status != EffectStarted {
		t.Fatalf("k2 = %+v, want started", got)
	}
}

// An endpoint may use a call id twice. The second call's start is the latest
// word: the first one's result must not pass for its own.
func TestLedgerStartAfterFinishIsANewCall(t *testing.T) {
	store := NewStore(t.TempDir())
	l := store.NewLedger("sess")
	l.StartEffect("k", "T", "u")
	l.FinishEffect("k", "T", "u", []llm.ContentBlock{llm.TextBlock("done")}, false, "")
	l.StartEffect("k", "T", "u")
	effects, _ := store.LoadEffects("sess")
	if effects["k"].Status != EffectStarted {
		t.Fatalf("k = %+v, want started", effects["k"])
	}
}

func TestLoadEffectsMissingFileIsEmpty(t *testing.T) {
	store := NewStore(t.TempDir())
	effects, err := store.LoadEffects("none")
	if err != nil || len(effects) != 0 {
		t.Fatalf("effects=%v err=%v, want empty and no error", effects, err)
	}
}

func TestLoadEffectsSkipsATornFinalLine(t *testing.T) {
	store := NewStore(t.TempDir())
	l := store.NewLedger("sess")
	l.FinishEffect("k1", "T", "u1", []llm.ContentBlock{llm.TextBlock("ok")}, false, "")
	f, err := os.OpenFile(store.EffectPath("sess"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"key":"k2","status":"finis`) // torn write
	f.Close()

	effects, err := store.LoadEffects("sess")
	if err != nil {
		t.Fatal(err)
	}
	if len(effects) != 1 || effects["k1"].Status != EffectFinished {
		t.Fatalf("effects=%+v, want only the intact k1", effects)
	}
}
