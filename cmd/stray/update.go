package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/update"
	"github.com/Jacob-Rose/stray/internal/version"
)

// stray update [--check]: install the latest release over this binary.
func cmdUpdate(ctx context.Context, args []string) error {
	check := len(args) == 1 && args[0] == "--check"
	if len(args) > 0 && !check {
		return fmt.Errorf("usage: stray update [--check]")
	}
	tag, err := update.Latest(ctx)
	if err != nil {
		return err
	}
	cur := version.Version
	if !update.Newer(tag, cur) {
		fmt.Printf("Stray %s is up to date (latest %s).\n", cur, tag)
		if !check {
			renameAfterUpdate(ctx)
		}
		return nil
	}
	if check {
		fmt.Printf("Update available: %s → %s (run stray update)\n", cur, tag)
		return nil
	}
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	if err := update.Apply(ctx, tag, exe); err != nil {
		return err
	}
	fmt.Printf("Updated Stray %s → %s (%s).\n", cur, tag, exe)
	if renameAfterUpdate(ctx) {
		return nil // which restarted the service
	}
	if notSudo() != nil {
		fmt.Println("The background service keeps running the old version until it restarts: log out and in, or run `stray service install` without sudo.")
		return nil
	}
	if restarted, hint, err := restartService(); err != nil {
		fmt.Printf("Couldn't restart the background service: %v\nRestart it by hand: %s\n", err, hint)
	} else if restarted {
		fmt.Println("Restarted the background service.")
	} else if hint != "" {
		fmt.Printf("The background service isn't running. To start it: %s\n", hint)
	}
	return nil
}

func renameAfterUpdate(ctx context.Context) bool {
	exe, _ := update.Executable()
	to := renameTarget(exe)
	renamed, err := finishRename(ctx)
	if err != nil {
		fmt.Printf("Couldn't move everything to the name stray: %v\nRun stray update again to retry.\n", err)
	} else if renamed {
		fmt.Println("The program, its service and its saved data now all go by the name stray.")
		if runtime.GOOS == "darwin" && to != exe {
			fmt.Println("If you gave rt Full Disk Access, macOS needs you to give it to stray too.")
		}
		if filepath.Dir(to) != filepath.Dir(exe) {
			fmt.Printf("It moved to %s. Open a new terminal to use the stray command.\n", filepath.Dir(to))
		}
	}
	return renamed
}

var errRestart = errors.New("restart into updated binary")

// autoUpdate runs inside the daemon: shortly after start, then daily. On a
// successful update it cancels the daemon so it can re-exec the new binary.
// Off with: stray config auto_update off. Dev builds (go install) never update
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
