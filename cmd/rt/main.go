// rt is the repo-tracker agent and CLI, installed on every machine.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

const usage = `rt - repo-tracker agent

Setup:
  rt add [path] [--privacy meta|paths|stats] [-y]    track this folder (or path): a repo or a folder of repos
  rt roots add <path> [...]           the same, path required
  rt roots list | rt roots remove <path>
  rt ignore <path>                    never report this repo/folder (privacy off)
  rt privacy <path> <level>           per-repo privacy override
  rt settings                         change these in one screen: names or counts per folder, updates, …
  rt config [key [value]]             show/set: hide_paths, deny_extra, path_hash_key, auto_update
  rt enroll <server-url> <code>       connect this device to a server

Use:
  rt status [--all]                   every tracked checkout (scans now)
  rt ui [--port N] [--no-open]        the same in your browser: per-remote push status, changed files
  rt preview [<name>]                 exactly what would be sent to the server
  rt sync                             scan once and upload, then exit
  rt daemon [--log file]              run the watcher + sync loop (foreground)
  rt service install|uninstall|status run the daemon at login (systemd/launchd/Task Scheduler)
  rt hooks install|uninstall|status   global git hooks that tag agent work
  rt mark <tool> [--session id] | rt mark --clear   tag this worktree as agent work
  rt update [--check]                 install the latest release (the daemon does this daily)
  rt uninstall [--purge] [--dry-run]  remove rt, its service and hooks; asks before deleting saved data
  rt version
`

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Printf("rt %s\nschema v%d, %s/%s\n", version.String(), proto.SchemaVersion, runtime.GOOS, runtime.GOARCH)
	case "help", "--help", "-h":
		fmt.Print(usage)
	case "update":
		err = cmdUpdate(ctx, args[1:])
	case "uninstall":
		err = cmdUninstall(ctx, args[1:]) // opens (and deletes) the store itself
	case "hook":
		// Called by git; must be fast, silent and always succeed.
		runHook(args[1:])
	default:
		err = withStore(func(st *agent.Store) error { return dispatch(ctx, st, args) })
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rt:", err)
		os.Exit(1)
	}
}

func withStore(fn func(*agent.Store) error) error {
	home, err := agent.HomeDir()
	if err != nil {
		return err
	}
	st, err := agent.OpenStore(home)
	if err != nil {
		return err
	}
	defer st.Close()
	return fn(st)
}

func dispatch(ctx context.Context, st *agent.Store, args []string) error {
	switch args[0] {
	case "add":
		return cmdAdd(ctx, st, args[1:], false)
	case "roots":
		return cmdRoots(ctx, st, args[1:])
	case "ignore":
		if len(args) != 2 {
			return fmt.Errorf("usage: rt ignore <path>")
		}
		return cmdPrivacy(st, []string{args[1], "off"})
	case "privacy":
		return cmdPrivacy(st, args[1:])
	case "settings":
		return cmdSettings(ctx, st, args[1:])
	case "config":
		return cmdConfig(st, args[1:])
	case "status":
		return cmdStatus(ctx, st, args[1:])
	case "preview":
		return cmdPreview(ctx, st, args[1:])
	case "enroll":
		return cmdEnroll(ctx, st, args[1:])
	case "sync":
		return cmdSync(ctx, st)
	case "daemon":
		return cmdDaemon(ctx, st, args[1:])
	case "service":
		return cmdService(ctx, args[1:])
	case "hooks":
		return cmdHooks(ctx, args[1:])
	case "mark":
		return cmdMark(ctx, args[1:])
	case "ui":
		return cmdUI(ctx, st, args[1:])
	}
	return fmt.Errorf("unknown command %q (see rt help)", args[0])
}
