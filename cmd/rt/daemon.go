package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
)

// cmdDaemon runs the watcher in the foreground (stray service installs it as a
// user service). RT_LOG=debug for per-change logs.
func cmdDaemon(ctx context.Context, st *agent.Store, args []string) error {
	var out io.Writer = os.Stderr
	if len(args) == 2 && args[0] == "--log" {
		_ = os.MkdirAll(filepath.Dir(args[1]), 0o755)
		f, err := os.OpenFile(args[1], os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if fi, err := f.Stat(); err == nil && fi.Size() > 5<<20 {
			_ = f.Truncate(0) // crude rotation: the log is for troubleshooting only
		}
		out = f
	} else if len(args) != 0 {
		return fmt.Errorf("usage: stray daemon [--log file]")
	}
	level := slog.LevelInfo
	if os.Getenv("RT_LOG") == "debug" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	restart := false
	go autoUpdate(ctx, st, log, func() { restart = true; cancel() })
	err := agent.NewDaemon(st, log).Run(ctx)
	if restart {
		st.Close() // flush SQLite before the process image is replaced
		return reexec()
	}
	return err
}
