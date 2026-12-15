//go:build windows

package main

import (
	"os"
	"os/exec"

	"github.com/Jacob-Rose/central-repo-tracker/internal/update"
)

// reexec starts the updated binary and lets this process exit.
func reexec() error {
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
