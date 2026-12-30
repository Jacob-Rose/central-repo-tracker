package agent

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// With nothing pending the event loop has no timer running, and a change from
// any source (a file event, or another goroutine such as a server hint) still
// starts it.
func TestDaemonDoesNotTickWhenIdle(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	repo := fixtures.Clean(t, e.root, "watched")

	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.Coll = e.c
	d.Quiet, d.MaxWait, d.BackstopEvery = 150*time.Millisecond, time.Second, 0
	collects := make(chan struct{}, 100)
	d.OnIdle = func() { collects <- struct{}{} }
	var ticks atomic.Int64
	d.onTick = func() { ticks.Add(1) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "watched") != nil })

	idle := func(when string) {
		t.Helper()
		settle(t, collects, time.Second)
		n := ticks.Load()
		time.Sleep(3 * debounceTick)
		if got := ticks.Load() - n; got != 0 {
			t.Errorf("%s: %d ticks while idle, want 0", when, got)
		}
	}
	collected := func(what string) {
		t.Helper()
		select {
		case <-collects:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: never collected", what)
		}
	}

	idle("after the initial scan")
	fixtures.Write(t, filepath.Join(repo, "README.md"), "changed\n")
	collected("file event")
	idle("after a file event")
	d.mark(repo, "", true) // what the hint and sync loops do
	collected("mark from another goroutine")
	idle("after a mark")
	fixtures.Clean(t, e.root, "newcomer") // a rescan, not a collect
	waitFor(t, "new repo", func() bool { return pendingFor(t, e.st, "newcomer") != nil })
	idle("after a rescan")
}
