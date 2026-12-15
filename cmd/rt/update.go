package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/update"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

// rt update [--check]: install the latest release over this binary.
func cmdUpdate(ctx context.Context, args []string) error {
	check := len(args) == 1 && args[0] == "--check"
	if len(args) > 0 && !check {
		return fmt.Errorf("usage: rt update [--check]")
	}
	tag, err := update.Latest(ctx)
	if err != nil {
		return err
	}
	cur := version.Version
	if !update.Newer(tag, cur) {
		fmt.Printf("rt %s is up to date (latest %s).\n", cur, tag)
		return nil
	}
	if check {
		fmt.Printf("Update available: %s → %s (run rt update)\n", cur, tag)
		return nil
	}
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	if err := update.Apply(ctx, tag, exe); err != nil {
		return err
	}
	fmt.Printf("Updated rt %s → %s (%s).\n", cur, tag, exe)
	switch runtime.GOOS {
	case "linux":
		fmt.Println("If the background service runs, restart it: systemctl --user restart repo-tracker")
	case "darwin":
		fmt.Println("If the background service runs, restart it: launchctl kickstart -k gui/$(id -u)/dev.repo-tracker.agent")
	case "windows":
		fmt.Println("If the background service runs, restart it: schtasks /End /TN repo-tracker && schtasks /Run /TN repo-tracker")
	}
	return nil
}

var errRestart = errors.New("restart into updated binary")

// autoUpdate runs inside the daemon: shortly after start, then daily. On a
// successful update it cancels the daemon so it can re-exec the new binary.
// Off with: rt config auto_update off. Dev builds (go install) never update
// themselves.
func autoUpdate(ctx context.Context, st *agent.Store, log *slog.Logger, restart func()) {
	if !update.IsRelease(version.Version) {
		log.Info("auto-update off for development builds (install a release to enable it)")
		return
	}
	exe, err := update.Executable()
	if err != nil {
		return
	}
	update.Cleanup(exe)
	wait := 10 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 24 * time.Hour
		if st.Get("auto_update") == "off" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		tag, err := update.Latest(cctx)
		if err == nil && update.Newer(tag, version.Version) {
			log.Info("updating", "from", version.Version, "to", tag)
			if err = update.Apply(cctx, tag, exe); err == nil {
				cancel()
				log.Info("updated; restarting", "version", tag)
				restart()
				return
			}
		}
		cancel()
		if err != nil && !errors.Is(err, update.ErrNoRelease) {
			log.Warn("update check failed", "err", err)
			wait = 6 * time.Hour
		}
	}
}
