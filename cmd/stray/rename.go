package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/gitx"
	"github.com/Jacob-Rose/stray/internal/update"
)

// The program used to be called rt. An installed agent updates itself in
// place, so it keeps that name until finishRename makes it stray: copy it,
// move the service and git hooks over, and only then delete rt. It runs from
// `stray update` and the installers, never from the daemon, which can't
// restart its own service on every system.

// finishRename reports whether it renamed anything. When it fails, rt is
// still there and everything works as before; running it again carries on.
func finishRename(ctx context.Context) (bool, error) {
	exe, err := update.Executable()
	if err != nil {
		return false, err
	}
	if update.NewName(exe) == "" {
		return false, nil
	}
	if err := notSudo(); err != nil { // it would miss the user's service and hooks
		return false, err
	}
	r := renamer{exe: exe, moveService: moveService, removeExe: func(p string) error {
		if err := stopOthers(p); err != nil {
			return err
		}
		return removeExe(p)
	}}
	return r.run(ctx)
}

type renamer struct {
	exe         string
	moveService func(from, to string) error
	removeExe   func(string) error
}

func (r renamer) run(ctx context.Context) (bool, error) {
	to := update.NewName(r.exe)
	if to == "" {
		return false, nil
	}
	alias := update.Command(r.exe)
	if _, err := os.Lstat(to); err == nil && to != alias && !isStray(ctx, to) {
		return false, fmt.Errorf("%s is another program, so this one is still called rt", to)
	}
	b, err := os.ReadFile(r.exe)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(to+".new", b, 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(to+".new", to); err != nil {
		_ = os.Remove(to + ".new")
		return false, err
	}
	if hooksInstalled(ctx) {
		if err := installHooks(ctx, to); err != nil {
			return false, err
		}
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
	return true, r.removeExe(r.exe)
}

// isStray recognizes a copy left by a rename that didn't finish.
func isStray(ctx context.Context, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	return err == nil && strings.HasPrefix(string(out), "stray ")
}

func hooksInstalled(ctx context.Context) bool {
	out, err := gitx.Run(ctx, "", "config", "--global", "--get-regexp", `^hook\.`+hookPrefix)
	return err == nil && len(out) > 0
}

// repoint swaps the program in a service file, leaving the rest (RT_HOME and
// the like) as it was. Already done is fine.
func repoint(file, before, from, to, after string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	s := string(b)
	if strings.Contains(s, before+to+after) {
		return nil
	}
	if !strings.Contains(s, before+from+after) {
		return fmt.Errorf("%s doesn't run %s, so the program is still called rt; run `rt service install`, then `rt update`", file, from)
	}
	return os.WriteFile(file, []byte(strings.Replace(s, before+from+after, before+to+after, 1)), 0o644)
}

// moveService makes the installed service, if there is one, run to.
func moveService(from, to string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		unit := systemdUnitPath(home)
		if _, err := os.Stat(unit); os.IsNotExist(err) {
			return nil
		}
		if err := repoint(unit, "ExecStart=", from, to, " daemon"); err != nil {
			return err
		}
		if err := run("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		return run("systemctl", "--user", "try-restart", serviceName)
	case "darwin":
		plist := launchdPlistPath(home)
		if _, err := os.Stat(plist); os.IsNotExist(err) {
			return nil
		}
		if err := repoint(plist, "<string>", from, to, "</string>"); err != nil {
			return err
		}
		if err := stopLaunchd(); err != nil {
			return err
		}
		return run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plist)
	case "windows":
		if !taskExists() {
			return nil
		}
		if err := createTask(to, serviceLog(home)); err != nil {
			return err
		}
		_ = schtasks("/End", "/TN", serviceName)
		if err := stopOthers(from); err != nil {
			return err
		}
		return startTask(to, serviceLog(home))
	}
	return nil
}
