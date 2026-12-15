//go:build !windows

package main

import (
	"os"
	"syscall"

	"github.com/Jacob-Rose/central-repo-tracker/internal/update"
)

// reexec replaces this process with the (updated) binary, keeping the PID,
// so systemd/launchd see an uninterrupted service.
func reexec() error {
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}
