package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Which committed-on worktrees prune-merged-worktrees.sh removes: those whose
// work is on main, however it got there, and no others.
func TestPruneMergedWorktrees(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	script, err := filepath.Abs("prune-merged-worktrees.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Opening it makes go test's cache notice when the script changes.
	if _, err := os.ReadFile(script); err != nil {
		t.Fatal(err)
	}
	const landed = `put "$wt" a one; git merge -q --ff-only work; `
	for _, tc := range []struct {
		name   string
		setup  string // runs in the main checkout; $wt is the worktree on branch "work"
		remove bool
	}{
		{"squash of several commits", `
			put "$wt" a one; put "$wt" b two
			git merge -q --squash work; git commit -qm squash`, true},
		{"squash after merging main with a conflict", `
			put "$wt" base branch; put . base main
			git -C "$wt" merge -q main >/dev/null || true
			put "$wt" base both
			git merge -q --squash work; git commit -qm squash`, true},
		{"squash, then main moved on elsewhere", `
			put "$wt" a one; put "$wt" b two
			git merge -q --squash work; git commit -qm squash
			put . c later`, true},
		{"cherry-picked", `put "$wt" a one; put . c other; git cherry-pick work >/dev/null`, true},
		{"not merged", `put "$wt" a one; put "$wt" b two`, false},
		{"only part of it merged", `
			put "$wt" a one; put "$wt" b two
			git merge -q --squash work; git commit -qm squash
			put "$wt" c more`, false},
		{"merged, then undone on main", `
			put "$wt" a one; put "$wt" b two
			git merge -q --squash work; git commit -qm squash
			git revert --no-edit HEAD >/dev/null`, false},
		{"conflicts with main", `put "$wt" base branch; put . base main`, false},
		{"no net change", `put "$wt" a one; git -C "$wt" revert --no-edit HEAD >/dev/null; put . c other`, false},
		{"squashed, uncommitted work left", `
			put "$wt" a one; put "$wt" b two
			git merge -q --squash work; git commit -qm squash
			echo new >"$wt/untracked"`, false},
		// flag= runs it as the git hooks do.
		{"hook, not opted in", landed + `flag=`, false},
		{"hook, opted in", landed + `flag=; git config repo-tracker.pruneWorktrees true`, true},
		{"hook, opted out", landed + `flag=; git config repo-tracker.pruneWorktrees false`, false},
		{"hook, setting unreadable", landed + `flag=; git config repo-tracker.pruneWorktrees maybe`, false},
		{"-n wins over the setting", landed + `flag=-n; git config repo-tracker.pruneWorktrees true`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			wt := filepath.Join(dir, "wt")
			main := filepath.Join(dir, "main")
			if err := os.Mkdir(main, 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", `set -eu
				put() { echo "$3" >"$1/$2"; git -C "$1" add "$2"; git -C "$1" commit -qm "$2: $3"; }
				git init -q -b main .
				put . base start
				git worktree add -q -b work "$wt"
				`+tc.setup+`
				"$script" ${flag-"-f"}`)
			cmd.Dir = main
			for _, e := range os.Environ() {
				if !strings.HasPrefix(e, "GIT_") {
					cmd.Env = append(cmd.Env, e)
				}
			}
			cmd.Env = append(cmd.Env, "wt="+wt, "script="+script,
				"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
				"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
				"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			_, err = os.Stat(wt)
			if removed := os.IsNotExist(err); removed != tc.remove {
				t.Errorf("removed = %v, want %v\n%s", removed, tc.remove, out)
			}
		})
	}
}
