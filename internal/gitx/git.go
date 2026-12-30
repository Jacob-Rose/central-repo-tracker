// Package gitx runs read-only git commands and parses their machine-readable
// output. Every command runs with optional locks disabled so the tracker never
// takes index.lock and can't collide with the user or an agent running git.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DefaultTimeout bounds every git invocation.
var DefaultTimeout = 30 * time.Second

// GitBinary can be overridden in tests.
var GitBinary = "git"

// Run executes git in dir and returns stdout. Stderr is folded into the error.
func Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, []string{"GIT_OPTIONAL_LOCKS=0"}, []string{"--no-optional-locks"}, args...)
}

// run is Run with the given environment and git options (those before the
// subcommand) in place of the ones that turn optional locks off.
func run(ctx context.Context, dir string, env, opts []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	full := []string{"-c", "core.quotepath=off", "-c", "color.ui=never"}
	if runtime.GOOS == "windows" {
		// Windows has no executable bit. A repo cloned on Linux (dual boot,
		// shared drive) says core.fileMode=true, which would report every
		// executable file as modified.
		full = append(full, "-c", "core.fileMode=false")
	}
	full = append(append(full, opts...), args...)
	cmd := exec.CommandContext(ctx, GitBinary, full...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), env...),
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_PAGER=cat",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("git %s: timed out after %s", args[0], DefaultTimeout)
		}
		return stdout.Bytes(), &Error{Args: args, Stderr: msg, Err: err}
	}
	return stdout.Bytes(), nil
}

type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, e.Stderr)
}

func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns the git exit code, or -1.
func ExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// Dirs locates a checkout's git directories.
type Dirs struct {
	Toplevel  string // working tree root
	GitDir    string // per-worktree git dir (.git, or .git/worktrees/<name>)
	CommonDir string // shared git dir (refs, objects, worktrees/)
}

// IsLinkedWorktree reports whether this checkout is a linked worktree.
func (d Dirs) IsLinkedWorktree() bool { return filepath.Clean(d.GitDir) != filepath.Clean(d.CommonDir) }

// WorktreeName is the name under <common>/worktrees/ for a linked worktree.
func (d Dirs) WorktreeName() string {
	if !d.IsLinkedWorktree() {
		return ""
	}
	return filepath.Base(d.GitDir)
}

func ResolveDirs(ctx context.Context, dir string) (Dirs, error) {
	out, err := Run(ctx, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return Dirs{}, err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 3 {
		return Dirs{}, fmt.Errorf("rev-parse: unexpected output %q", out)
	}
	return Dirs{Toplevel: lines[0], GitDir: lines[1], CommonDir: lines[2]}, nil
}

// Op reports an in-progress operation in a worktree's git dir, or "".
func Op(gitDir string) string {
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(gitDir, name))
		return err == nil
	}
	switch {
	case exists("rebase-merge"):
		return "rebase"
	case exists("rebase-apply/applying"):
		return "am"
	case exists("rebase-apply"):
		return "rebase"
	case exists("MERGE_HEAD"):
		return "merge"
	case exists("CHERRY_PICK_HEAD"):
		return "cherry-pick"
	case exists("REVERT_HEAD"):
		return "revert"
	case exists("BISECT_LOG"):
		return "bisect"
	}
	return ""
}

// IgnoredDirs lists directories git ignores in a worktree (relative, with a
// trailing slash), so watchers can skip them entirely.
func IgnoredDirs(ctx context.Context, dir string) ([]string, error) {
	out, err := Run(ctx, dir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory")
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, p := range strings.Split(string(out), "\x00") {
		if strings.HasSuffix(p, "/") {
			dirs = append(dirs, p)
		}
	}
	return dirs, nil
}

// CheckIgnored returns the subset of paths (relative to dir) that git ignores.
func CheckIgnored(ctx context.Context, dir string, paths []string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, GitBinary, "--no-optional-locks", "check-ignore", "-z", "--stdin")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil && ExitCode(err) != 1 { // 1 = nothing ignored
		return nil, err
	}
	ign := map[string]bool{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			ign[p] = true
		}
	}
	return ign, nil
}
