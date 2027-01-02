package update

import (
	"os"
	"path/filepath"
	"runtime"
)

// The command people type is `stray`, but the program on disk stays rt (or
// rt.exe): installed agents look for that name in a release, and services and
// git hooks run it by path. So `stray` is a small alias beside it, which also
// means an update never has to replace two files.

// shim is stray.cmd: Windows needs extra rights to make a symlink. Going to a
// label that doesn't exist ends the batch file, and the rest of the line still
// runs (npm's commands do the same). So cmd doesn't come back to this file,
// which `stray uninstall` has deleted by then, rt's exit code is the result,
// and Ctrl-C doesn't ask "Terminate batch job?". title undoes goto's side
// effect on the window title.
const shim = "@goto #_undefined_# 2>NUL || title %COMSPEC% & \"%~dp0rt.exe\" %*\r\n"

// commandPath is where the alias for exe goes, or "" when exe isn't named rt.
func commandPath(exe string) string {
	name, alias := "rt", "stray"
	if runtime.GOOS == "windows" {
		name, alias = "rt.exe", "stray.cmd"
	}
	if filepath.Base(exe) != name {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), alias)
}

// AddCommand puts the stray command next to exe if nothing has that name yet.
// Failing is fine (a package manager's folder isn't writable): rt still works.
func AddCommand(exe string) {
	p := commandPath(exe)
	if p == "" {
		return
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		return
	}
	if runtime.GOOS == "windows" {
		_ = os.WriteFile(p, []byte(shim), 0o755)
		return
	}
	_ = os.Symlink(filepath.Base(exe), p)
}

// Command is the path of exe's stray command, or "" if there is none or the
// file with that name is something else.
func Command(exe string) string {
	p := commandPath(exe)
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		if b, err := os.ReadFile(p); err != nil || string(b) != shim {
			return ""
		}
		return p
	}
	if to, err := os.Readlink(p); err != nil || to != filepath.Base(exe) && to != exe {
		return ""
	}
	return p
}
