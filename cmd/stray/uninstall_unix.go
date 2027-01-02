//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
)

// stopOthers is only needed on Windows: systemd and launchd stop the daemon
// together with its service.
func stopOthers(string) error { return nil }

func removeExe(exe string) error { return removeFile(exe) }

// moveUserPath is for Windows, the only system where the folder changes.
func moveUserPath(_, _ string) error { return nil }

const (
	pathComment    = "# stray"
	oldPathComment = "# rt (repo-tracker)"
)

// cleanPath takes out the lines install.sh added to a shell startup file to
// put dir on PATH, and names the files it changed.
func cleanPath(userHome, dir string) (string, error) {
	var changed []string
	for _, name := range []string{".zshrc", ".bashrc", ".bash_profile", ".profile", ".config/fish/config.fish"} {
		rc := filepath.Join(userHome, name)
		b, err := os.ReadFile(rc)
		if err != nil {
			continue
		}
		out, ok := dropPathLines(string(b), userHome, dir)
		if !ok {
			continue
		}
		// Written in place: the file may be a symlink into a dotfiles repo.
		if err := os.WriteFile(rc, []byte(out), 0o644); err != nil {
			return strings.Join(changed, ", "), err
		}
		changed = append(changed, rc)
	}
	return strings.Join(changed, ", "), nil
}

// dropPathLines removes install.sh's comment, the PATH line right under it and
// the blank line above. A PATH line without the comment is the user's own.
func dropPathLines(rc, userHome, dir string) (string, bool) {
	lines := strings.Split(rc, "\n")
	var out []string
	changed := false
	for i := 0; i < len(lines); i++ {
		if (lines[i] == pathComment || lines[i] == oldPathComment) && i+1 < len(lines) && sameDir(pathLineDir(lines[i+1], userHome), dir) {
			if n := len(out); n > 0 && out[n-1] == "" {
				out = out[:n-1]
			}
			i++
			changed = true
			continue
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n"), changed
}

// pathLineDir is the folder a line written by install.sh adds, or "".
func pathLineDir(line, userHome string) string {
	d, ok := strings.CutPrefix(line, `export PATH="`)
	if ok {
		d, ok = strings.CutSuffix(d, `:$PATH"`)
	} else if d, ok = strings.CutPrefix(line, `fish_add_path "`); ok {
		d, ok = strings.CutSuffix(d, `"`)
	}
	if !ok {
		return ""
	}
	if rest, ok := strings.CutPrefix(d, "$HOME/"); ok {
		return filepath.Join(userHome, rest)
	}
	return d
}

func sameDir(a, b string) bool {
	if a == "" {
		return false
	}
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}
