// rt is the repo-tracker agent and CLI, installed on every machine.
package main

import (
	"fmt"
	"os"
	"runtime"

	"repotracker/internal/proto"
	"repotracker/internal/version"
)

const usage = `rt - repo-tracker agent

Usage:
  rt version            print version information
  rt help               show this help

Coming next (see PLAN.md §7):
  rt status             local view of every tracked checkout (Phase 2)
  rt roots add <path>   add a folder to scan for repos       (Phase 2)
  rt enroll <code>      connect this device to a server      (Phase 2)
  rt preview            show exactly what would be sent      (Phase 3)
  rt hooks install      optional git hooks fast path         (Phase 4)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		return
	}
	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Printf("rt %s\nschema v%d, %s/%s\n", version.String(), proto.SchemaVersion, runtime.GOOS, runtime.GOARCH)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "rt: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
}
