// Package fixtures builds throwaway git repositories in every state the
// collector has to understand. Tests call these; nothing here ships.
package fixtures

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// isolation makes git ignore the developer's global/system config (hooks,
// aliases, fsmonitor…).
var isolation = map[string]string{
	"GIT_CONFIG_GLOBAL":   os.DevNull,
	"GIT_CONFIG_NOSYSTEM": "1",
	"GIT_AUTHOR_NAME":     "Fixture",
	"GIT_AUTHOR_EMAIL":    "fixture@example.invalid",
	"GIT_COMMITTER_NAME":  "Fixture",
	"GIT_COMMITTER_EMAIL": "fixture@example.invalid",
}

// Isolate isolates git for the rest of the test.
func Isolate(t testing.TB) {
	t.Helper()
	for k, v := range isolation {
		t.Setenv(k, v)
	}
}

// IsolateProcess isolates git for the whole test binary. Call it from TestMain
// in packages whose tests run in parallel, which t.Setenv doesn't allow.
func IsolateProcess() {
	for k, v := range isolation {
		os.Setenv(k, v)
	}
}

// Git runs git in dir and fails the test on error. Returns trimmed stdout.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "init.defaultBranch=main", "-c", "protocol.file.allow=always",
		"-c", "advice.detachedHead=false", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// GitMayFail runs git and returns the error instead of failing (for commands
// that are expected to stop with a conflict).
func GitMayFail(t testing.TB, dir string, args ...string) error {
	t.Helper()
	full := append([]string{"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	_, err := cmd.CombinedOutput()
	return err
}

func Write(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Init creates an empty repo (unborn branch) under base/name.
func Init(t testing.TB, base, name string) string {
	t.Helper()
	dir := filepath.Join(base, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "init", "-q")
	return dir
}

// Clean creates a repo with one commit on main.
func Clean(t testing.TB, base, name string) string {
	t.Helper()
	dir := Init(t, base, name)
	Write(t, filepath.Join(dir, "README.md"), "hello\n")
	Write(t, filepath.Join(dir, "src", "main.go"), "package main\n")
	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "-qm", "initial")
	return dir
}

// WithUpstream creates a bare "remote", a clone tracking it, and returns
// (clone, bare). The clone is in sync.
func WithUpstream(t testing.TB, base, name string) (string, string) {
	t.Helper()
	src := Clean(t, base, name+"-src")
	bare := filepath.Join(base, name+".git")
	Git(t, base, "clone", "-q", "--bare", src, bare)
	clone := filepath.Join(base, name)
	Git(t, base, "clone", "-q", bare, clone)
	return clone, bare
}

// Commit appends to a file and commits it.
func Commit(t testing.TB, dir, file, msg string) {
	t.Helper()
	p := filepath.Join(dir, file)
	old, _ := os.ReadFile(p)
	Write(t, p, string(old)+msg+"\n")
	Git(t, dir, "add", file)
	Git(t, dir, "commit", "-qm", msg)
}

// Mixed creates a repo with staged, unstaged, staged+unstaged, untracked,
// deleted and renamed files, and awkward filenames.
func Mixed(t testing.TB, base, name string) string {
	t.Helper()
	dir := Clean(t, base, name)
	Write(t, filepath.Join(dir, "to-rename.txt"), "r\n")
	Write(t, filepath.Join(dir, "to-delete.txt"), "d\n")
	Write(t, filepath.Join(dir, "both.txt"), "b\n")
	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "-qm", "more")

	Write(t, filepath.Join(dir, "staged-new.txt"), "s\n")             // A.
	Git(t, dir, "add", "staged-new.txt")                              //
	Write(t, filepath.Join(dir, "README.md"), "hello\nchanged\n")     // .M
	Write(t, filepath.Join(dir, "both.txt"), "b\nstaged\n")           // MM
	Git(t, dir, "add", "both.txt")                                    //
	Write(t, filepath.Join(dir, "both.txt"), "b\nstaged\nunstaged\n") //
	Git(t, dir, "mv", "to-rename.txt", "renamed.txt")                 // R.
	if err := os.Remove(filepath.Join(dir, "to-delete.txt")); err != nil {
		t.Fatal(err) // .D
	}
	Write(t, filepath.Join(dir, "untracked dir", "with space.txt"), "u\n") // ??
	Write(t, filepath.Join(dir, "ünïcødé.txt"), "u\n")                     // ??
	Write(t, filepath.Join(dir, "line\nbreak.txt"), "u\n")                 // ??
	Write(t, filepath.Join(dir, ".gitignore"), "*.log\n")                  // ??
	Write(t, filepath.Join(dir, "ignored.log"), "x\n")                     // ignored
	return dir
}

// Conflict creates a repo stopped in a merge conflict.
func Conflict(t testing.TB, base, name string) string {
	t.Helper()
	dir := Clean(t, base, name)
	Git(t, dir, "checkout", "-qb", "other")
	Write(t, filepath.Join(dir, "README.md"), "other\n")
	Git(t, dir, "commit", "-qam", "other")
	Git(t, dir, "checkout", "-q", "main")
	Write(t, filepath.Join(dir, "README.md"), "mine\n")
	Git(t, dir, "commit", "-qam", "mine")
	if err := GitMayFail(t, dir, "merge", "other"); err == nil {
		t.Fatal("expected merge conflict")
	}
	return dir
}

// Rebasing creates a repo stopped mid-rebase on a conflict.
func Rebasing(t testing.TB, base, name string) string {
	t.Helper()
	dir := Clean(t, base, name)
	Git(t, dir, "checkout", "-qb", "feature")
	Write(t, filepath.Join(dir, "README.md"), "feature\n")
	Git(t, dir, "commit", "-qam", "feature")
	Git(t, dir, "checkout", "-q", "main")
	Write(t, filepath.Join(dir, "README.md"), "main\n")
	Git(t, dir, "commit", "-qam", "main")
	Git(t, dir, "checkout", "-q", "feature")
	if err := GitMayFail(t, dir, "rebase", "main"); err == nil {
		t.Fatal("expected rebase conflict")
	}
	return dir
}

// Detached creates a repo with HEAD detached at the first commit.
func Detached(t testing.TB, base, name string) string {
	t.Helper()
	dir := Clean(t, base, name)
	first := Git(t, dir, "rev-parse", "HEAD")
	Commit(t, dir, "README.md", "second")
	Git(t, dir, "checkout", "-q", first)
	return dir
}

// Stashed creates a repo with two stash entries and a clean tree.
func Stashed(t testing.TB, base, name string) string {
	t.Helper()
	dir := Clean(t, base, name)
	Write(t, filepath.Join(dir, "README.md"), "one\n")
	Git(t, dir, "stash", "-q")
	Write(t, filepath.Join(dir, "README.md"), "two\n")
	Git(t, dir, "stash", "-q")
	return dir
}

// Worktrees creates a main repo with three linked worktrees: a normal one on a
// new branch with an uncommitted edit, a locked one, and one whose directory
// was deleted (prunable). Returns (main, normal, locked, prunablePath).
func Worktrees(t testing.TB, base, name string) (string, string, string, string) {
	t.Helper()
	dir := Clean(t, base, name)
	normal := filepath.Join(base, name+"-wt-agent")
	Git(t, dir, "worktree", "add", "-q", "-b", "claude/fix-login", normal)
	Write(t, filepath.Join(normal, "README.md"), "agent edit\n")

	locked := filepath.Join(base, name+"-wt-locked")
	Git(t, dir, "worktree", "add", "-q", "-b", "locked-branch", locked)
	Git(t, dir, "worktree", "lock", "--reason", "on usb", locked)

	gone := filepath.Join(base, name+"-wt-gone")
	Git(t, dir, "worktree", "add", "-q", "-b", "gone-branch", gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	return dir, normal, locked, gone
}

// Submodule creates a repo with a submodule whose working tree is dirty.
func Submodule(t testing.TB, base, name string) string {
	t.Helper()
	sub := Clean(t, base, name+"-sub")
	dir := Clean(t, base, name)
	Git(t, dir, "submodule", "add", "-q", sub, "vendor/sub")
	Git(t, dir, "commit", "-qm", "add submodule")
	Commit(t, filepath.Join(dir, "vendor", "sub"), "README.md", "new commit in submodule")
	return dir
}
