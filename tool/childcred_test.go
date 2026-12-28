//go:build !windows

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A call's own credential replaces the installed one, with its groups; the
// installed one still applies to calls without one.
func TestChildCredentialOverride(t *testing.T) {
	withChild(t, &ChildProcess{Credential: &Credential{UID: 4242, GID: 4343}})
	cmd := exec.Command("true")
	if err := applyChild(cmd, &Credential{UID: 5000, GID: 5001, Groups: []uint32{77}}); err != nil {
		t.Fatal(err)
	}
	c := cmd.SysProcAttr.Credential
	if c == nil || c.Uid != 5000 || c.Gid != 5001 || len(c.Groups) != 1 || c.Groups[0] != 77 || c.NoSetGroups {
		t.Fatalf("override credential: %+v", c)
	}
	cmd = exec.Command("true")
	if err := applyChild(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if c := cmd.SysProcAttr.Credential; c == nil || c.Uid != 4242 || c.Groups == nil || len(c.Groups) != 0 {
		t.Fatalf("installed credential: %+v", c)
	}
}

// The group list on the command is a copy: a caller changing its Credential
// afterwards does not change a child already prepared.
func TestChildCredentialGroupsCopied(t *testing.T) {
	SetChildProcess(nil)
	cred := &Credential{UID: 1, GID: 1, Groups: []uint32{5}}
	cmd := exec.Command("true")
	if err := PrepareChildAs(cmd, nil, true, cred); err != nil {
		t.Fatal(err)
	}
	cred.Groups[0] = 6
	if g := cmd.SysProcAttr.Credential.Groups; len(g) != 1 || g[0] != 5 {
		t.Fatalf("groups: %v", g)
	}
	if cmd.Env == nil {
		t.Fatal("env=true must build the environment")
	}
}

// A call credential never lifts Deny: a host that refuses every child refuses
// it with or without one.
func TestChildCredentialKeepsDeny(t *testing.T) {
	deny := errors.New("jail down")
	withChild(t, &ChildProcess{Deny: deny})
	if err := PrepareChildAs(exec.Command("true"), nil, true, &Credential{UID: 1, GID: 1}); !errors.Is(err, deny) {
		t.Fatalf("PrepareChildAs: %v", err)
	}
	if err := applyChild(exec.Command("true"), &Credential{UID: 1, GID: 1}); !errors.Is(err, deny) {
		t.Fatalf("applyChild: %v", err)
	}
}

// As root, every way a call starts a process runs it as the call's own
// credential: Bash (foreground and background), Monitor and a shell session.
func TestChildCredentialRuns(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to switch users")
	}
	withChild(t, &ChildProcess{Credential: &Credential{UID: 65534, GID: 65534}, CleanEnv: true, Home: "/"})
	cred := &Credential{UID: 4711, GID: 4712, Groups: []uint32{4713}}
	const want = "4711 4712 4712 4713"
	ids := "echo $(id -u) $(id -g) $(id -G)"

	raw, _ := json.Marshal(map[string]any{"command": ids})
	res, _ := NewBash().Call(context.Background(), raw, &ToolContext{WorkingDir: "/", ChildCredential: cred})
	if got := strings.TrimSpace(res.Flatten()); got != want {
		t.Fatalf("Bash ids: %q, want %q", got, want)
	}
	res, _ = NewBash().Call(context.Background(), raw, &ToolContext{WorkingDir: "/"})
	if got := strings.TrimSpace(res.Flatten()); got != "65534 65534 65534" {
		t.Fatalf("Bash without a call credential: %q", got)
	}

	m, err := NewManager("childcred-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Cleanup)
	task, err := m.Spawn(SpawnSpec{Command: ids, WorkingDir: "/", Credential: cred})
	if err != nil {
		t.Fatal(err)
	}
	m.Wait(context.Background(), task.ID, 10*time.Second)
	if out, _ := m.Output(task.ID, 0); strings.TrimSpace(out) != want {
		t.Fatalf("background ids: %q, want %q", out, want)
	}

	if !ptySupported() {
		return
	}
	s, err := m.openSession(ids+"; sleep 2", "/", nil, false, cred, 24, 80, "hands-free", nil)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, _, _ := s.readSince(0, 0, 4096, false)
		if strings.Contains(out, want) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session ids: %q, want %q", out, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
