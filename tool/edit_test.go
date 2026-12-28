package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Edit must keep the target's mode: the atomic write renames a fresh temp file
// over the original, and a naive temp file would carry the default 0o644.
func TestEditPreservesMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exec.sh")
	if err := os.WriteFile(path, []byte("echo old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o750); err != nil {
		t.Fatal(err)
	}
	run(t, NewEdit(), dir, map[string]any{"file_path": "exec.sh", "old_string": "old", "new_string": "new"})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("mode: got %o want 750", info.Mode().Perm())
	}
	if b, _ := os.ReadFile(path); string(b) != "echo new\n" {
		t.Fatalf("content: %q", b)
	}
}

// A match that differs only in whitespace should be named and shown, not just
// reported missing.
func TestEditWhitespaceNearMiss(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f.go"), []byte("line one\nfoo  :=  bar()\nline three\n"), 0o644)
	r := run(t, NewEdit(), dir, map[string]any{"file_path": "f.go", "old_string": "foo := bar()", "new_string": "foo := baz()"})
	if !r.IsError {
		t.Fatalf("expected not-found error, got: %q", r.Flatten())
	}
	out := r.Flatten()
	if !strings.Contains(out, "near-match") || !strings.Contains(out, "foo  :=  bar()") {
		t.Fatalf("expected whitespace hint with the real region, got: %q", out)
	}
	// The file is untouched on a failed match.
	if b, _ := os.ReadFile(filepath.Join(dir, "f.go")); !strings.Contains(string(b), "foo  :=  bar()") {
		t.Fatalf("file changed on failed edit: %q", b)
	}
}

// A genuinely absent string gets the terse message, no bogus near-match.
func TestEditNoNearMiss(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("alpha\nbeta\n"), 0o644)
	r := run(t, NewEdit(), dir, map[string]any{"file_path": "f.txt", "old_string": "gamma", "new_string": "delta"})
	if !r.IsError || strings.Contains(r.Flatten(), "near-match") {
		t.Fatalf("expected plain not-found, got: %q", r.Flatten())
	}
}

// Multiple matches without replace_all stay an error, and the message is
// actionable: the count and how to proceed.
func TestEditMultiMatchActionable(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x x x\n"), 0o644)
	r := run(t, NewEdit(), dir, map[string]any{"file_path": "f.txt", "old_string": "x", "new_string": "y"})
	if !r.IsError {
		t.Fatalf("expected non-unique error")
	}
	out := r.Flatten()
	if !strings.Contains(out, "3 matches") || !strings.Contains(out, "replace_all") {
		t.Fatalf("expected count and remedy, got: %q", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f.txt")); string(b) != "x x x\n" {
		t.Fatalf("file changed on rejected edit: %q", b)
	}
}

// The common case — one exact unique match — edits exactly as before and the
// result carries a short diff of the change.
func TestEditUniqueMatchDiff(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\nworld\n"), 0o644)
	r := run(t, NewEdit(), dir, map[string]any{"file_path": "a.txt", "old_string": "world", "new_string": "gophers"})
	if r.IsError {
		t.Fatalf("unexpected error: %q", r.Flatten())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "hello\ngophers\n" {
		t.Fatalf("edit: %q", b)
	}
	out := r.Flatten()
	if !strings.Contains(out, "Edited a.txt (1 replacement") {
		t.Fatalf("missing summary: %q", out)
	}
	for _, want := range []string{"@@ line 2 @@", "-world", "+gophers"} {
		if !strings.Contains(out, want) {
			t.Fatalf("diff missing %q in: %q", want, out)
		}
	}
}

// MultiEdit is atomic and preserves mode; a failing edit leaves the file alone.
func TestMultiEditAtomicAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.txt")
	os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o644)
	os.Chmod(path, 0o640)

	// First edit matches, second does not: nothing is written.
	r := run(t, NewMultiEdit(), dir, map[string]any{
		"file_path": "m.txt",
		"edits": []any{
			map[string]any{"old_string": "one", "new_string": "ONE"},
			map[string]any{"old_string": "nope", "new_string": "X"},
		},
	})
	if !r.IsError {
		t.Fatalf("expected abort on missing match")
	}
	if b, _ := os.ReadFile(path); string(b) != "one\ntwo\nthree\n" {
		t.Fatalf("partial write on abort: %q", b)
	}

	// All edits match: applied, mode preserved.
	run(t, NewMultiEdit(), dir, map[string]any{
		"file_path": "m.txt",
		"edits": []any{
			map[string]any{"old_string": "one", "new_string": "ONE"},
			map[string]any{"old_string": "three", "new_string": "THREE"},
		},
	})
	if b, _ := os.ReadFile(path); string(b) != "ONE\ntwo\nTHREE\n" {
		t.Fatalf("multiedit: %q", b)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode: got %o want 640", info.Mode().Perm())
	}
}
