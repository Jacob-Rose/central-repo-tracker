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

// shim is stray.cmd: Windows needs extra rights to make a symlink. It's one
// line because `stray uninstall` deletes the file while it runs. The codes are
// spelled out (rt only uses these two) because a bare exit /b reports success.
const shim = "@\"%~dp0rt.exe\" %* && exit /b 0 || exit /b 1\r\n"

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
