package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/0xmanhnv/corvid/llm"
)

// The effect ledger records what a keyed, side-effecting tool call did, so a
// resume can tell a call that finished from one that only started. It lives in
// a file next to the main transcript (<sessionID>.effects.jsonl) and is written
// append-only with the same crash behaviour as the transcript: a start record
// before the call is dispatched, a finish record (with the recorded result)
// after it returns.
//
// The ledger is deliberately separate from the conversation log. A finish
// record is written the moment the tool returns, before the tool_result reaches
// the conversation, so a crash in the gap between the two still leaves proof the
// effect completed — which is exactly the gap that used to make a resumed run
// repeat the call.

// EffectStatus is the stage a ledger record captures.
type EffectStatus string

const (
	// EffectStarted: the keyed call was dispatched; its result is not yet known.
	EffectStarted EffectStatus = "started"
	// EffectFinished: the keyed call returned; Content/IsError/Code hold its
	// recorded result.
	EffectFinished EffectStatus = "finished"
)

// EffectRecord is one line of the effect ledger: the state of a keyed call,
// identified by its stable operation key (tool.OperationKey).
type EffectRecord struct {
	Key       string             `json:"key"`
	Tool      string             `json:"tool"`
	ToolUseID string             `json:"tool_use_id"`
	Status    EffectStatus       `json:"status"`
	Timestamp string             `json:"timestamp,omitempty"`
	Content   []llm.ContentBlock `json:"content,omitempty"` // finished only: the recorded result
	IsError   bool               `json:"is_error,omitempty"`
	Code      llm.Code           `json:"code,omitempty"`
}

// EffectPath is the ledger file for a top-level session.
func (s *Store) EffectPath(sessionID string) string {
	return filepath.Join(s.dir, sessionID+".effects.jsonl")
}

// Ledger appends keyed-call records to a session's effect ledger. Append errors
// are retained (Err) rather than fatal, like Writer: a failing disk degrades to
// no deduplication, never a crash. Safe for concurrent use.
type Ledger struct {
	store *Store
	path  string
	now   func() time.Time

	mu  sync.Mutex
	err error
}

// NewLedger returns a Ledger for a session's effect file.
func (s *Store) NewLedger(sessionID string) *Ledger {
	return &Ledger{store: s, path: s.EffectPath(sessionID), now: time.Now}
}

// Err returns the first append error encountered, if any.
func (l *Ledger) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *Ledger) append(rec EffectRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec.Timestamp = l.now().UTC().Format(time.RFC3339Nano)
	if err := l.store.appendEffect(l.path, rec); err != nil && l.err == nil {
		l.err = err
	}
}

// StartEffect records that a keyed call with this operation key has begun. It
// implements harness.EffectLedger.
func (l *Ledger) StartEffect(key, toolName, toolUseID string) {
	l.append(EffectRecord{Key: key, Tool: toolName, ToolUseID: toolUseID, Status: EffectStarted})
}

// FinishEffect records the keyed call's completion together with the result the
// conversation will carry, so a resume can return it without re-running the
// tool. It implements harness.EffectLedger.
func (l *Ledger) FinishEffect(key, toolName, toolUseID string, content []llm.ContentBlock, isError bool, code llm.Code) {
	l.append(EffectRecord{
		Key: key, Tool: toolName, ToolUseID: toolUseID, Status: EffectFinished,
		Content: content, IsError: isError, Code: code,
	})
}

// appendEffect writes one ledger record as a single JSONL line, reusing the
// store's directory creation and torn-line repair (same as Append).
func (s *Store) appendEffect(path string, rec EffectRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := openAppend(path)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], st.Size()-1); err == nil && last[0] != '\n' {
			buf.WriteByte('\n')
		}
	}
	buf.Write(b)
	buf.WriteByte('\n')
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	if s.sync {
		if err := f.Sync(); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

// LoadEffects reads a session's effect ledger and folds it to the latest state
// per operation key: a finished record supersedes a start record for the same
// key. A missing file yields an empty map and no error. A torn final line (a
// crash mid-write) is skipped, so the rest of the ledger still loads.
func (s *Store) LoadEffects(sessionID string) (map[string]EffectRecord, error) {
	f, err := os.Open(s.EffectPath(sessionID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]EffectRecord{}, nil
		}
		return nil, err
	}
	defer f.Close()
	out := map[string]EffectRecord{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec EffectRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue // torn or corrupt line: skip, keep the rest
		}
		// A finished record wins; a later start never downgrades a finish.
		if prev, ok := out[rec.Key]; ok && prev.Status == EffectFinished && rec.Status != EffectFinished {
			continue
		}
		out[rec.Key] = rec
	}
	if err := sc.Err(); err != nil {
		return out, err
	}
	return out, nil
}
