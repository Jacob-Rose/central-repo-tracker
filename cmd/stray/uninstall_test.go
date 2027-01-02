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

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/proto"
	"github.com/Jacob-Rose/stray/internal/update"
)

type uninstallEnv struct {
	uninstaller
	marker, foreign, gitConfig string
	command                    string
	cleaned                    bool
}

func (e *uninstallEnv) exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func (e *uninstallEnv) db() string { return filepath.Join(e.state, "agent.db") }

// uninstallSetup is a machine with everything stray can leave behind.
func uninstallSetup(t *testing.T) *uninstallEnv {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := &uninstallEnv{gitConfig: filepath.Join(dir, "gitconfig")}
	t.Setenv("GIT_CONFIG_GLOBAL", e.gitConfig)
	put(e.gitConfig, "[user]\n\tname = me\n[hook \"stray-post-commit\"]\n\tevent = post-commit\n\tcommand = stray hook post-commit\n[hook \"repo-tracker-post-merge\"]\n\tevent = post-merge\n\tcommand = rt hook post-merge\n")

	e.state, e.userHome = filepath.Join(dir, "state"), dir
	e.exe, e.log = filepath.Join(dir, "bin", "rt"), filepath.Join(dir, "logs", "stray.log")
	if runtime.GOOS == "windows" {
		e.exe += ".exe"
	}
	put(e.exe, "x")
	update.AddCommand(e.exe)
	e.command = update.Command(e.exe)
	put(e.exe+".old", "x")
	put(filepath.Join(dir, "bin", ".stray-update-123"), "")
	put(e.log, "x")

	repo := filepath.Join(dir, "code", "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := agent.WriteMarker(filepath.Join(repo, ".git"), agent.Marker{Tool: "claude"}); err != nil {
		t.Fatal(err)
	}
	e.marker = filepath.Join(repo, ".git", agent.MarkerFile)

	st, err := agent.OpenStore(e.state)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddRoot(agent.Root{Path: filepath.Dir(repo), Privacy: proto.DefaultPrivacy}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CheckoutFor("path:"+repo, repo); err != nil {
		t.Fatal(err)
	}
	st.Close()
	put(filepath.Join(e.state, "index-copies", "1"), "x")
	e.foreign = filepath.Join(e.state, "mine.txt")

	e.stopService = func() error { return nil }
	e.removeExe = os.Remove
	e.cleanPath = func(string) (string, error) { e.cleaned = true; return "", nil }
	return e
}

func (e *uninstallEnv) check(t *testing.T, program, data bool) {
	t.Helper()
	cfg, _ := os.ReadFile(e.gitConfig)
	for what, c := range map[string]struct{ got, want bool }{
		"program":    {e.exists(e.exe), program},
		"command":    {e.exists(e.command), program},
		".old":       {e.exists(e.exe + ".old"), program},
		"log":        {e.exists(e.log), program},
		"hooks":      {strings.Contains(string(cfg), "[hook "), program},
		"index copy": {e.exists(filepath.Join(e.state, "index-copies")), program},
		"signals":    {e.exists(filepath.Join(e.state, "signals")), program},
		"database":   {e.exists(e.db()), data},
		"tag":        {e.exists(e.marker), data},
	} {
		if c.got != c.want {
			t.Errorf("%s: exists = %v, want %v", what, c.got, c.want)
		}
	}
	if !strings.Contains(string(cfg), "name = me") {
		t.Error("lost the user's git config")
	}
	if !e.exists(filepath.Dir(e.marker)) {
		t.Error("touched the repository")
	}
}

func TestUninstallAnswers(t *testing.T) {
	for _, c := range []struct {
		name, answers string
		args          []string
		program, data bool
	}{
		{"no", "n\n", nil, true, true},
		{"yes, keep data", "y\nn\n", nil, false, true},
		{"yes, default keeps data", "y\n\n", nil, false, true},
		{"yes to both", "y\ny\n", nil, false, false},
		{"-y keeps data", "", []string{"-y"}, false, true},
		{"-y --purge", "", []string{"-y", "--purge"}, false, false},
		{"--purge asks once", "y\n", []string{"--purge"}, false, false},
		{"--purge can be refused", "n\n", []string{"--purge"}, true, true},
		{"dry run", "", []string{"-y", "--purge", "--dry-run"}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := uninstallSetup(t)
			answer(t, c.answers)
			if err := e.run(context.Background(), c.args); err != nil {
				t.Fatal(err)
			}
			e.check(t, c.program, c.data)
			if e.exists(e.state) != c.data {
				t.Errorf("state folder exists = %v", !c.data)
			}
			if e.cleaned == c.program {
				t.Errorf("PATH cleaned = %v", e.cleaned)
			}
		})
	}
}

func TestUninstallStopsWhenServiceWont(t *testing.T) {
	e := uninstallSetup(t)
	e.stopService = func() error { return errors.New("no bus") }
	if err := e.run(context.Background(), []string{"-y", "--purge"}); err == nil {
		t.Fatal("no error")
	}
	e.check(t, true, true)
}

// STRAY_HOME and the program's folder may hold other things.
func TestUninstallLeavesOtherFiles(t *testing.T) {
	e := uninstallSetup(t)
	other := filepath.Join(filepath.Dir(e.exe), "othertool")
	for _, p := range []string{e.foreign, other} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.run(context.Background(), []string{"-y", "--purge"}); err != nil {
		t.Fatal(err)
	}
	e.check(t, false, false)
	if !e.exists(e.foreign) || !e.exists(other) {
		t.Error("deleted a file that isn't stray's")
	}
	if e.cleaned {
		t.Error("took a folder with other programs off PATH")
	}
}

func TestUninstallUsage(t *testing.T) {
	e := uninstallSetup(t)
	for _, args := range [][]string{{"--purge", "--keep-data"}, {"--what"}} {
		if err := e.run(context.Background(), args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	e.check(t, true, true)
}

// A program in a folder this user may not change, like Program Files.
func TestUninstallProgramNeedsAdmin(t *testing.T) {
	e := uninstallSetup(t)
	e.removeExe = func(p string) error { return &os.PathError{Op: "remove", Path: p, Err: os.ErrPermission} }
	e.removeProgram = func(string, []string) error { return errors.New("declined") }
	if err := e.run(context.Background(), []string{"-y"}); err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatal(err)
	}
	e.removeProgram = func(exe string, _ []string) error { return os.RemoveAll(filepath.Dir(exe)) }
	if err := e.run(context.Background(), []string{"-y"}); err != nil {
		t.Fatal(err)
	}
	if !e.cleaned {
		t.Error("left the folder on PATH")
	}
}
