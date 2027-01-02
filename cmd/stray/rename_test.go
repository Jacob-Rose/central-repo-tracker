package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Jacob-Rose/stray/internal/update"
)

func renameSetup(t *testing.T) (r renamer, to string) {
	t.Helper()
	dir := t.TempDir()
	r.exe, to = filepath.Join(dir, "rt"), filepath.Join(dir, "stray")
	if runtime.GOOS == "windows" {
		r.exe, to = r.exe+".exe", to+".exe"
	}
	if err := os.WriteFile(r.exe, []byte("program"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	r.moveService = func(string, string) error { return nil }
	r.removeExe = os.Remove
	return r, to
}

func TestRename(t *testing.T) {
	r, to := renameSetup(t)
	ctx := context.Background()
	update.AddCommand(r.exe)
	if err := installHooks(ctx, r.exe); err != nil {
		t.Fatal(err)
	}
	moved := ""
	r.moveService = func(from, to string) error {
		if _, err := os.Stat(from); err != nil {
			t.Error("rt was gone before the service moved")
		}
		moved = to
		return nil
	}
	if ok, err := r.run(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if fi, err := os.Lstat(to); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("stray: %v, %v", fi, err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(to)); len(ents) != 2 { // and gitconfig
		t.Errorf("left: %v", ents)
	}
	out, _ := exec.Command("git", "config", "--global", "--get", "hook."+hookPrefix+"post-commit.command").Output()
	if got, want := strings.TrimSpace(string(out)), shellQuote(to)+" hook post-commit"; got != want {
		t.Errorf("hook runs %q, want %q", got, want)
	}
	if moved != to {
		t.Errorf("service runs %q", moved)
	}
	r.exe = to
	if ok, err := r.run(ctx); ok || err != nil {
		t.Errorf("again: %v, %v", ok, err)
	}
}

func TestRenameKeepsRtWhenItFails(t *testing.T) {
	r, to := renameSetup(t)
	r.moveService = func(string, string) error { return errors.New("no bus") }
	if ok, err := r.run(context.Background()); ok || err == nil {
		t.Fatal(ok, err)
	}
	if _, err := os.Stat(r.exe); err != nil {
		t.Error("deleted rt")
	}

	// Someone else's stray stays.
	if err := os.WriteFile(to, []byte("theirs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.run(context.Background()); ok || err == nil {
		t.Fatal(ok, err)
	}
	if b, _ := os.ReadFile(to); string(b) != "theirs" {
		t.Error("replaced another program")
	}
}

func TestRepoint(t *testing.T) {
	dir := t.TempDir()
	d := svcData{Exe: "/h/bin/rt", Log: "/h/rt.log", Env: []string{"RT_HOME=/h/bin/rt"}, EnvKV: []struct{ K, V string }{{"RT_HOME", "/x"}}}
	unit, plist := filepath.Join(dir, "u"), filepath.Join(dir, "p")
	if err := errors.Join(writeTemplate(unit, systemdUnit, d), writeTemplate(plist, launchdPlist, d)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time there's nothing to do
		if err := repoint(unit, "ExecStart=", "/h/bin/rt", "/h/bin/stray", " daemon"); err != nil {
			t.Fatal(err)
		}
		if err := repoint(plist, "<string>", "/h/bin/rt", "/h/bin/stray", "</string>"); err != nil {
			t.Fatal(err)
		}
	}
	for f, want := range map[string]string{unit: "ExecStart=/h/bin/stray daemon", plist: "<string>/h/bin/stray</string><string>daemon</string>"} {
		if b, _ := os.ReadFile(f); !strings.Contains(string(b), want) {
			t.Errorf("no %q in:\n%s", want, b)
		}
	}
	if b, _ := os.ReadFile(unit); !strings.Contains(string(b), "RT_HOME=/h/bin/rt\n") {
		t.Errorf("changed the environment:\n%s", b)
	}
	if err := repoint(unit, "ExecStart=", "/other/rt", "/other/stray", " daemon"); err == nil {
		t.Error("accepted a service that runs something else")
	}
}
