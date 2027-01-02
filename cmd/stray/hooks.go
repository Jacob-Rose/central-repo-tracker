package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/gitx"
)

// Config-based hooks (git ≥ 2.54): hook.<name>.event / hook.<name>.command in
// the global config. They run alongside a repo's own .git/hooks and husky &
// co, so installing them never clobbers anything. The daemon already sees
// every git change via the filesystem; the hooks only add attribution: when
// a git command runs inside a coding agent, the worktree gets tagged.

var hookEvents = []string{"post-commit", "post-checkout", "post-merge", "post-rewrite", "reference-transaction"}

const hookPrefix = "stray-"

func cmdHooks(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: stray hooks install|uninstall|status")
	}
	switch args[0] {
	case "install":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if err := installHooks(ctx, exe); err != nil {
			return err
		}
		fmt.Println("Installed global git hooks (they never block git and always exit 0).")
		if v, _ := gitx.Run(ctx, "", "version"); !hooksSupported(string(v)) {
			fmt.Printf("Note: %s may not run config-based hooks (need 2.54+); they'll start working after a git upgrade.\n", strings.TrimSpace(string(v)))
		}
		return nil
	case "uninstall":
		if err := removeHooks(ctx); err != nil {
			return err
		}
		fmt.Println("Removed Stray git hooks.")
		return nil
	case "status":
		out, _ := gitx.Run(ctx, "", "config", "--global", "--get-regexp", `^hook\.`+hookPrefix)
		if len(out) == 0 {
			fmt.Println("Not installed.")
		} else {
			fmt.Print(string(out))
		}
		return nil
	}
	return fmt.Errorf("usage: stray hooks install|uninstall|status")
}

func installHooks(ctx context.Context, exe string) error {
	for _, ev := range hookEvents {
		name := "hook." + hookPrefix + ev
		if _, err := gitx.Run(ctx, "", "config", "--global", "--replace-all", name+".event", ev); err != nil {
			return fmt.Errorf("git config: %w (config-based hooks need git 2.54 or newer)", err)
		}
		cmd := shellQuote(exe) + " hook " + ev
		if _, err := gitx.Run(ctx, "", "config", "--global", "--replace-all", name+".command", cmd); err != nil {
			return err
		}
	}
	return nil
}

// removeHooks takes the hooks out of the global git config. Having none, or no
// git, is fine.
func removeHooks(ctx context.Context) error {
	return errors.Join(removeHooksNamed(ctx, hookPrefix), removeHooksNamed(ctx, oldHookPrefix))
}

func removeHooksNamed(ctx context.Context, prefix string) error {
	for _, ev := range hookEvents {
		name := "hook." + prefix + ev
		if out, err := gitx.Run(ctx, "", "config", "--global", "--get-regexp", "^"+strings.ReplaceAll(name, ".", `\.`)+`\.`); err != nil || len(out) == 0 {
			continue
		}
		if _, err := gitx.Run(ctx, "", "config", "--global", "--remove-section", name); err != nil {
			return fmt.Errorf("git hooks: %w", err)
		}
	}
	return nil
}

func hooksSupported(v string) bool {
	var maj, min int
	fmt.Sscanf(strings.TrimPrefix(strings.TrimSpace(v), "git version "), "%d.%d", &maj, &min)
	return maj > 2 || maj == 2 && min >= 54
}

func shellQuote(s string) string {
	if !strings.ContainsAny(s, " '\"$`\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runHook is invoked by git. It must be quick, silent and always succeed.
func runHook(args []string) {
	defer func() { recover() }()
	if len(args) == 0 {
		return
	}
	if args[0] == "reference-transaction" {
		// Drain refs from stdin; act only once the transaction is committed.
		buf := make([]byte, 32<<10)
		for {
			if _, err := os.Stdin.Read(buf); err != nil {
				break
			}
		}
		if len(args) < 2 || args[1] != "committed" {
			return
		}
	}
	if os.Getenv("STRAY_HOOK_DISABLE") != "" {
		return
	}
	m := agent.DetectRuntime(os.Getenv)
	if m == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return
	}
	gitDir := strings.TrimSpace(string(out))
	// Rewrite only when something changed or the marker is getting old, so
	// the daemon isn't woken up for nothing.
	if old := agent.ReadMarker(gitDir); old != nil && old.Tool == m.Tool && old.SessionID == m.SessionID &&
		time.Now().Unix()-old.At < 3600 {
		return
	}
	_ = agent.WriteMarker(gitDir, *m)
}

func cmdMark(ctx context.Context, args []string) error {
	out, err := gitx.Run(ctx, ".", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return fmt.Errorf("not inside a git checkout")
	}
	gitDir := strings.TrimSpace(string(out))
	if len(args) == 1 && args[0] == "--clear" {
		agent.ReadMarker(gitDir) // takes over one with the old name
		err := os.Remove(gitDir + string(os.PathSeparator) + agent.MarkerFile)
		if os.IsNotExist(err) {
			err = nil
		}
		return err
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if m := agent.ReadMarker(gitDir); m != nil {
			fmt.Printf("%s (%s, %s)\n", m.Tool, m.Source, time.Unix(m.At, 0).Format(time.DateTime))
			return nil
		}
		return fmt.Errorf("usage: stray mark <tool> [--session id] | stray mark --clear")
	}
	m := agent.Marker{Tool: args[0], Source: "mark"}
	if len(args) == 3 && args[1] == "--session" {
		m.SessionID = args[2]
	}
	return agent.WriteMarker(gitDir, m)
}
