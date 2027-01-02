// stray is the agent and CLI, installed on every machine. It used to be called
// rt: see rename.go.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/oldenv"
	"github.com/Jacob-Rose/stray/internal/proto"
	"github.com/Jacob-Rose/stray/internal/update"
	"github.com/Jacob-Rose/stray/internal/version"
)

const usage = `stray - find the work you forgot to push

Setup:
  stray add [path] [--privacy meta|paths|stats] [-y]    track this folder (or path): a repo or a folder of repos
  stray roots add <path> [...]           the same, path required
  stray roots list | stray roots remove <path>
  stray ignore <path>                    never report this repo/folder (privacy off)
  stray privacy <path> <level>           per-repo privacy override
  stray settings                         change these in one screen: names or counts per folder, updates, …
  stray config [key [value]]             show/set: hide_paths, deny_extra, path_hash_key, auto_update
  stray enroll <server-url> <code>       connect this device to a server

Use:
  stray status [--all]                   every tracked checkout (scans now)
  stray ui [--port N] [--no-open]        the same in your browser: per-remote push status, changed files
  stray preview [<name>]                 exactly what would be sent to the server
  stray sync                             scan once and upload, then exit
  stray daemon [--log file]              run the watcher + sync loop (foreground)
  stray service install|uninstall|status run the daemon at login (systemd/launchd/Task Scheduler)
  stray hooks install|uninstall|status   global git hooks that tag agent work
  stray mark <tool> [--session id] | stray mark --clear   tag this worktree as agent work
  stray update [--check]                 install the latest release (the daemon does this daily)
  stray uninstall [--purge] [--dry-run]  remove Stray, its service and hooks; asks before deleting saved data
  stray version
`

func main() {
	oldenv.Adopt()
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Here, so that an agent updated from a version without it gets it too.
	if args[0] != "hook" && args[0] != "uninstall" && args[0] != removeProgramCmd {
		if exe, err := update.Executable(); err == nil {
			update.AddCommand(exe)
		}
	}

	var err error
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Printf("stray %s\nschema v%d, %s/%s\n", version.String(), proto.SchemaVersion, runtime.GOOS, runtime.GOARCH)
	case "help", "--help", "-h":
		fmt.Print(usage)
	case "update":
		err = cmdUpdate(ctx, args[1:])
	case "uninstall":
		err = cmdUninstall(ctx, args[1:]) // opens (and deletes) the store itself
	case removeProgramCmd: // uninstall runs this as administrator on Windows
		err = removeProgramHere()
	case "finish-rename": // for the installers; `stray update` does it too
		_, err = finishRename(ctx)
	case "hook":
		// Called by git; must be fast, silent and always succeed.
		runHook(args[1:])
	default:
		err = withStore(func(st *agent.Store) error { return dispatch(ctx, st, args) })
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "stray:", err)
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
			return fmt.Errorf("usage: stray ignore <path>")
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
	return fmt.Errorf("unknown command %q (see stray help)", args[0])
}
