package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAddCommand(t *testing.T) {
	name := "rt"
	if runtime.GOOS == "windows" {
		name = "rt.exe"
	}
	exe := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := Command(exe); got != "" {
		t.Fatalf("before: %q", got)
	}
	AddCommand(exe)
	AddCommand(exe) // again is fine
	cmd := Command(exe)
	if cmd == "" {
		t.Fatal("no command")
	}
	if runtime.GOOS != "windows" {
		if out, err := exec.Command(cmd, "a b", "c").Output(); err != nil || string(out) != "a b c\n" {
			t.Errorf("ran %q, %v", out, err)
		}
	}

	// Someone else's stray is neither replaced nor called ours.
	if err := os.Remove(cmd); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cmd, []byte("theirs"), 0o755); err != nil {
		t.Fatal(err)
	}
	AddCommand(exe)
	if b, _ := os.ReadFile(cmd); string(b) != "theirs" || Command(exe) != "" {
		t.Errorf("took over another program: %q, %q", b, Command(exe))
	}

	// A binary under another name gets none.
	other := filepath.Join(t.TempDir(), "rt-dev")
	AddCommand(other)
	if ents, _ := os.ReadDir(filepath.Dir(other)); len(ents) != 0 {
		t.Errorf("made %v", ents)
	}
}
