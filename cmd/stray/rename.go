package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/gitx"
	"github.com/Jacob-Rose/stray/internal/update"
)

// The app used to be called repo-tracker, and its program rt. An older install
// updates itself in place, so it keeps those names until finishRename moves it:
// the program, the service, the git hooks and the saved data. It runs from
// `stray update`, `stray service install` and the installers, never from the
// daemon, which can't replace its own service on every system.

var oldService = serviceNames{"repo-tracker", "dev.repo-tracker.agent"}

const oldHookPrefix = "repo-tracker-"

// finishRename reports whether it moved anything. When it fails, what it
// didn't get to still works under the old name; running it again carries on.
func finishRename(ctx context.Context) (bool, error) {
	if notSudo() != nil {
		return false, nil // the rest belongs to the user, not to root
	}
	exe, err := update.Executable()
	if err != nil {
		return false, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	r := renamer{
		exe: exe, to: renameTarget(exe),
		pending: func() bool {
			return agent.StateToMove() || oldService.installed(home) || hooksInstalled(ctx, oldHookPrefix)
		},
		moveService: func(from, to string) error { return moveService(home, from, to) },
		removeExe: func(p string) error {
			if err := stopOthers(p); err != nil {
				return err
			}
			return removeExe(p)
		},
		movePath: moveUserPath,
	}
	return r.run(ctx)
}

// renameTarget is where the program at exe belongs: called stray, and on
// Windows in Programs\stray if it's in the folder install.ps1 used to make.
func renameTarget(exe string) string {
	to := exe
	if n := update.NewName(exe); n != "" {
		to = n
	}
	local := os.Getenv("LOCALAPPDATA")
	if runtime.GOOS != "windows" || local == "" {
		return to
	}
	a, err1 := os.Stat(filepath.Dir(exe))
	b, err2 := os.Stat(filepath.Join(local, "Programs", "rt"))
	if err1 == nil && err2 == nil && os.SameFile(a, b) {
		to = filepath.Join(local, "Programs", "stray", filepath.Base(to))
	}
	return to
}

type renamer struct {
	exe, to     string                      // where the program is, and where it belongs
	pending     func() bool                 // is anything but the program left to move?
	moveService func(from, to string) error // and the saved data
	removeExe   func(string) error
	movePath    func(from, to string) error // swaps a folder on PATH
}

func (r renamer) run(ctx context.Context) (bool, error) {
	to := r.to
	if to == r.exe { // the program itself is where it belongs
		if !r.pending() {
			return false, nil
		}
		if err := moveHooks(ctx, r.exe); err != nil {
			return false, err
		}
		return true, r.moveService(r.exe, r.exe)
	}
	alias := update.Command(r.exe)
	if _, err := os.Lstat(to); err == nil && to != alias && !isStray(ctx, to) {
		return false, fmt.Errorf("%s is another program, so this one stays %s", to, r.exe)
	}
	b, err := os.ReadFile(r.exe)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(to+".new", b, 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(to+".new", to); err != nil {
		_ = os.Remove(to + ".new")
		return false, err
	}
	if err := moveHooks(ctx, to); err != nil {
		return false, err
	}
	if err := r.moveService(r.exe, to); err != nil {
		return false, err
	}
	if alias != "" && alias != to { // stray.cmd
		if err := removeFile(alias); err != nil {
			return false, err
		}
	}
	if _, err := os.Lstat(r.exe + ".old"); err == nil {
		_ = r.removeExe(r.exe + ".old") // on Windows perhaps this very process
	}
	dir := filepath.Dir(r.exe)
	if dir == filepath.Dir(to) {
		return true, r.removeExe(r.exe)
	}
	if err := r.movePath(dir, filepath.Dir(to)); err != nil {
		return true, err
	}
	err = r.removeExe(r.exe)
	_ = os.Remove(dir) // only when empty
	return true, err
}

// isStray recognizes a copy left by a rename that didn't finish.
func isStray(ctx context.Context, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	return err == nil && strings.HasPrefix(string(out), "stray ")
}

func hooksInstalled(ctx context.Context, prefix string) bool {
	out, err := gitx.Run(ctx, "", "config", "--global", "--get-regexp", `^hook\.`+prefix)
	return err == nil && len(out) > 0
}

// moveHooks makes the git hooks, if installed, run exe under their new name.
func moveHooks(ctx context.Context, exe string) error {
	if !hooksInstalled(ctx, oldHookPrefix) && !hooksInstalled(ctx, hookPrefix) {
		return nil
	}
	if err := installHooks(ctx, exe); err != nil {
		return err
	}
	return removeHooksNamed(ctx, oldHookPrefix)
}

// moveService moves the installed service, if there is one, to its new name
// and makes it run to instead of from, and moves the saved data while it's
// stopped.
func moveService(home, from, to string) error {
	n := installedService(home)
	if !n.installed(home) {
		return agent.MoveState()
	}
	// One that was turned off stays off.
	start, enabled := true, true
	if runtime.GOOS == "linux" {
		enabled = exec.Command("systemctl", "--user", "is-enabled", "--quiet", n.name).Run() == nil
		start = enabled || exec.Command("systemctl", "--user", "is-active", "--quiet", n.name).Run() == nil
	}
	var text string // the new service file
	if n == oldService && runtime.GOOS != "windows" {
		var err error
		if text, err = renamedService(home, from, to); err != nil {
			return err
		}
	}
	if err := n.stop(home, from); err != nil {
		return err
	}
	if to != from { // from an earlier try
		if err := stopOthers(to); err != nil {
			return err
		}
	}
	// If this fails the service still finds its data, in the old place.
	stateErr := agent.MoveState()
	if n == oldService {
		if err := replaceService(home, to, text, enabled); err != nil {
			if start {
				_ = n.start(home, from)
			}
			return errors.Join(err, stateErr)
		}
		_ = os.MkdirAll(filepath.Dir(service.log(home)), 0o755)
		_ = os.Rename(oldService.log(home), service.log(home))
		if runtime.GOOS == "windows" {
			_ = os.Remove(filepath.Dir(oldService.log(home))) // only when empty
		}
	}
	if n == service && to != from && runtime.GOOS == "windows" {
		if err := createTask(service.name, to, service.log(home)); err != nil {
			return errors.Join(err, stateErr)
		}
	}
	if start {
		if err := service.start(home, to); err != nil {
			return errors.Join(fmt.Errorf("the service didn't start, try stray service install: %w", err), stateErr)
		}
	}
	return stateErr
}

// renamedService is the old service file with the new names in it. The rest
// (STRAY_HOME and the like) stays as it was.
func renamedService(home, from, to string) (string, error) {
	file, before, after := oldService.systemdUnitPath(home), "ExecStart=", " daemon"
	if runtime.GOOS == "darwin" {
		file, before, after = oldService.launchdPlistPath(home), "<string>", "</string>"
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	s := string(b)
	if !strings.Contains(s, before+from+after) {
		return "", fmt.Errorf("%s doesn't run %s; run `stray service uninstall`, then `stray service install`", file, from)
	}
	s = strings.Replace(s, before+from+after, before+to+after, 1)
	s = strings.Replace(s, "Description=repo-tracker agent", "Description=Stray agent", 1)
	s = strings.Replace(s, "<string>"+oldService.label+"</string>", "<string>"+service.label+"</string>", 1)
	if log := oldService.log(home); log != "" {
		s = strings.ReplaceAll(s, log, service.log(home))
	}
	return s, nil
}

// replaceService swaps the stopped old service for the new one, without
// starting it.
func replaceService(home, exe, text string, enabled bool) error {
	switch runtime.GOOS {
	case "linux":
		if err := os.WriteFile(service.systemdUnitPath(home), []byte(text), 0o644); err != nil {
			return err
		}
		if enabled {
			if err := run("systemctl", "--user", "disable", oldService.name); err != nil {
				_ = os.Remove(service.systemdUnitPath(home))
				return err
			}
		}
		if err := removeFile(oldService.systemdUnitPath(home)); err != nil {
			return err
		}
		if err := run("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if enabled {
			return run("systemctl", "--user", "enable", service.name)
		}
	case "darwin":
		if err := os.WriteFile(service.launchdPlistPath(home), []byte(text), 0o644); err != nil {
			return err
		}
		return removeFile(oldService.launchdPlistPath(home))
	case "windows":
		if err := createTask(service.name, exe, service.log(home)); err != nil {
			return err
		}
		if err := deleteTask(oldService.name); err != nil {
			_ = deleteTask(service.name) // or both would start at the next logon
			return err
		}
	}
	return nil
}
