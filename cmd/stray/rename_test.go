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
	r.to = to
	r.moveService = func(string, string) error { return nil }
	r.movePath = func(string, string) error { t.Error("changed PATH"); return nil }
	r.removeExe = os.Remove
	r.pending = func() bool { return false }
	return r, to
}

func TestRename(t *testing.T) {
	r, to := renameSetup(t)
	ctx := context.Background()
	update.AddCommand(r.exe)
	if out, err := exec.Command("git", "config", "--global", "hook."+oldHookPrefix+"post-commit.command", "rt").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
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

// The program has its new name already, the rest doesn't.
func TestRenameTheRest(t *testing.T) {
	r, to := renameSetup(t)
	ctx := context.Background()
	r.exe = to
	oldHook := "hook." + oldHookPrefix + "post-commit"
	for _, kv := range [][2]string{{oldHook + ".event", "post-commit"}, {oldHook + ".command", "x"}} {
		if out, err := exec.Command("git", "config", "--global", kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	r.pending = func() bool { return hooksInstalled(ctx, oldHookPrefix) }
	calls := 0
	r.moveService = func(from, got string) error {
		if calls++; from != to || got != to {
			t.Errorf("moved %s to %s", from, got)
		}
		return nil
	}
	for _, want := range []bool{true, false} { // the second time there's nothing to do
		if ok, err := r.run(ctx); ok != want || err != nil {
			t.Fatal(ok, err)
		}
	}
	if calls != 1 || hooksInstalled(ctx, oldHookPrefix) || !hooksInstalled(ctx, hookPrefix) {
		t.Errorf("%d moves; old hooks: %v, new hooks: %v", calls, hooksInstalled(ctx, oldHookPrefix), hooksInstalled(ctx, hookPrefix))
	}
}

// Windows: out of the folder install.ps1 used to make.
func TestRenameMovesFolder(t *testing.T) {
	r, _ := renameSetup(t)
	old := filepath.Dir(r.exe)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	r.to = filepath.Join(t.TempDir(), "stray", filepath.Base(r.to))
	path := ""
	r.movePath = func(from, to string) error { path = from + ">" + to; return nil }
	if ok, err := r.run(context.Background()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := os.Stat(r.to); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old folder is still there: %v", err)
	}
	if want := old + ">" + filepath.Dir(r.to); path != want {
		t.Errorf("PATH: %q, want %q", path, want)
	}
}

func TestRenamedService(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("has no service file")
	}
	home := t.TempDir()
	// The home folder's own name must survive.
	exe := "/src/repo-tracker/bin/rt"
	d := svcData{Exe: exe, Label: oldService.label, Log: oldService.log(home),
		Env: []string{"RT_HOME=" + exe}, EnvKV: []struct{ K, V string }{{"RT_HOME", "/src/repo-tracker"}}}
	file, tmpl := oldService.systemdUnitPath(home), systemdUnit
	want := []string{"ExecStart=/new/stray daemon\n", "RT_HOME=" + exe + "\n"}
	if runtime.GOOS == "darwin" {
		file, tmpl = oldService.launchdPlistPath(home), launchdPlist
		want = []string{"<string>/new/stray</string><string>daemon</string>", "<string>" + service.label + "</string>",
			"<string>" + service.log(home) + "</string>", "<string>/src/repo-tracker</string>"}
	}
	if err := writeTemplate(file, tmpl, d); err != nil {
		t.Fatal(err)
	}
	s, err := renamedService(home, exe, "/new/stray")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("no %q in:\n%s", w, s)
		}
	}
	if _, err := renamedService(home, "/other/rt", "/new/stray"); err == nil {
		t.Error("accepted a service that runs something else")
	}
}
