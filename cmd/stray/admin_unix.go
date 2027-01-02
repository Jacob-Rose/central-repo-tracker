//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// notSudo refuses sudo for what belongs to one user: the service, hooks and
// saved data would be looked for, or made, in root's home instead of theirs.
func notSudo() error {
	u := os.Getenv("SUDO_USER")
	if os.Geteuid() != 0 || u == "" || u == "root" {
		return nil
	}
	return fmt.Errorf("Stray is installed per user, and with sudo this would be root's, not %s's: run it without sudo (for root's own, unset SUDO_USER first)", u)
}

// removeProgram is for a program in a folder only root may change. Running all
// of uninstall with sudo would be wrong (notSudo), so it gives the one command
// that needs it.
func removeProgram(exe string, files []string) error {
	cmd := "sudo rm -f"
	for _, f := range append(files, exe) {
		cmd += " '" + strings.ReplaceAll(f, "'", `'\''`) + "'"
	}
	return fmt.Errorf("its folder needs root; finish with:\n  %s", cmd)
}

// The rest is Windows only.

var errWindowsOnly = errors.New("only on Windows")

func schtasks(...string) error        { return errWindowsOnly }
func taskExists(string) bool          { return false }
func createTask(_, _, _ string) error { return errWindowsOnly }
func startTask(_, _, _ string) error  { return errWindowsOnly }
func deleteTask(string) error         { return errWindowsOnly }
func removeProgramHere() error        { return errWindowsOnly }
