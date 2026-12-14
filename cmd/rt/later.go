package main

import (
	"context"
	"fmt"

	"repotracker/internal/agent"
)

func cmdDaemon(ctx context.Context, st *agent.Store) error {
	return fmt.Errorf("rt daemon arrives in Phase 4; use rt sync for now")
}

func cmdService(args []string) error { return fmt.Errorf("rt service arrives in Phase 6") }

func cmdHooks(args []string) error { return fmt.Errorf("rt hooks arrives in Phase 4.5") }

func runHook(args []string) {}
