package main

import (
	"context"
	"log/slog"
	"os"

	"repotracker/internal/agent"
)

// cmdDaemon runs the watcher in the foreground (rt service installs it as a
// user service). RT_LOG=debug for per-change logs.
func cmdDaemon(ctx context.Context, st *agent.Store) error {
	level := slog.LevelInfo
	if os.Getenv("RT_LOG") == "debug" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	return agent.NewDaemon(st, log).Run(ctx)
}
