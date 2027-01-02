package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// pendingFor returns the latest queued snapshot for a checkout name.
func pendingFor(t *testing.T, st *Store, name string) *proto.Snapshot {
	t.Helper()
	items, err := st.Pending(1000)
	if err != nil {
		t.Fatal(err)
	}
	var last *proto.Snapshot
	for _, it := range items {
		if it.Item.Snapshot != nil && it.Item.Snapshot.Name == name {
			last = it.Item.Snapshot
		}
	}
	return last
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDaemonReactsToEvents(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	repo := fixtures.Clean(t, e.root, "watched")
	fixtures.Write(t, filepath.Join(repo, ".gitignore"), "build/\n")
	fixtures.Git(t, repo, "add", ".gitignore")
	fixtures.Git(t, repo, "commit", "-qm", "ignore")
	os.MkdirAll(filepath.Join(repo, "build"), 0o755)

	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.Coll = e.c
	d.Quiet, d.MaxWait, d.BackstopEvery = 150*time.Millisecond, time.Second, 0
	collects := make(chan struct{}, 100)
	d.OnIdle = func() { collects <- struct{}{} }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "watched") != nil })

	// Editing a tracked file is seen via the working-tree watch.
	fixtures.Write(t, filepath.Join(repo, "README.md"), "changed\n")
	waitFor(t, "unstaged edit", func() bool {
		s := pendingFor(t, e.st, "watched")
		return s != nil && s.Counts.Unstaged == 1
	})

	// Staging is a pure .git/index change.
	fixtures.Git(t, repo, "add", "README.md")
	waitFor(t, "staged", func() bool {
		s := pendingFor(t, e.st, "watched")
		return s != nil && s.Counts.Staged == 1 && s.Counts.Unstaged == 0
	})

	// A new file in a new subdirectory: the new dir gets a watch on the fly.
	os.MkdirAll(filepath.Join(repo, "src", "deep"), 0o755)
	time.Sleep(100 * time.Millisecond)
	fixtures.Write(t, filepath.Join(repo, "src", "deep", "x.go"), "package x\n")
	waitFor(t, "untracked in new dir", func() bool {
		s := pendingFor(t, e.st, "watched")
		return s != nil && s.Counts.Untracked == 1
	})

	// Commit: refs/heads change.
	fixtures.Git(t, repo, "commit", "-qm", "edit")
	waitFor(t, "commit", func() bool {
		s := pendingFor(t, e.st, "watched")
		return s != nil && s.Counts.Staged == 0 && strings.HasPrefix(s.Head.Branch, "main")
	})

	// Ignored output must not cause a collect. First let the commit's
	// trailing events (reflog, index) settle so they aren't counted.
	settle(t, collects, 3*d.Quiet+time.Second)
	for i := 0; i < 5; i++ {
		fixtures.Write(t, filepath.Join(repo, "build", "out.o"), strings.Repeat("x", i))
	}
	time.Sleep(600 * time.Millisecond)
	if n := drain(collects); n != 0 {
		t.Errorf("ignored writes triggered %d collects", n)
	}

	// A new clone appearing in the root is picked up.
	fixtures.Clean(t, e.root, "newcomer")
	waitFor(t, "new repo", func() bool { return pendingFor(t, e.st, "newcomer") != nil })

	// A new linked worktree (agent style) is picked up via .git/worktrees.
	wt := filepath.Join(t.TempDir(), "agent-wt")
	fixtures.Git(t, repo, "worktree", "add", "-q", "-b", "claude/try", wt)
	waitFor(t, "new worktree", func() bool {
		items, _ := e.st.Pending(1000)
		for _, it := range items {
			if s := it.Item.Snapshot; s != nil && s.Kind == proto.KindLinkedWorktree && s.Head.Branch == "claude/try" {
				return true
			}
		}
		return false
	})
}

// settle waits until no collect has happened for a full quiet window.
func settle(t *testing.T, c chan struct{}, quiet time.Duration) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(quiet)
		if drain(c) == 0 {
			return
		}
	}
	t.Fatal("daemon never went quiet")
}

func drain(c chan struct{}) int {
	n := 0
	for {
		select {
		case <-c:
			n++
		default:
			return n
		}
	}
}

// Config changes made while the daemon runs (`stray add`, `stray privacy`, `stray
// config`) take effect without a restart.
func TestDaemonPicksUpConfigChanges(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "first")

	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.Coll = e.c
	d.Quiet, d.MaxWait, d.BackstopEvery = 150*time.Millisecond, time.Second, 0

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "first") != nil })

	// A root added after startup (what `stray add` does) is scanned.
	other := realPath(t.TempDir())
	repo := fixtures.Clean(t, other, "added-later")
	fixtures.Write(t, filepath.Join(repo, "notes.txt"), "x\n")
	if err := e.st.AddRoot(Root{Path: other, Privacy: proto.PrivacyMeta}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "new root", func() bool {
		s := pendingFor(t, e.st, "added-later")
		return s != nil && s.Counts.Untracked == 1 && len(s.Files) == 0
	})

	// A privacy override (`stray privacy <path> paths`) reaches the collector.
	if err := e.st.SetOverride(repo, proto.PrivacyPaths); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "override", func() bool {
		s := pendingFor(t, e.st, "added-later")
		return s != nil && s.Privacy == proto.PrivacyPaths && len(s.Files) == 1
	})
}

// Every checkout is watched before it is collected, on startup and on each
// rescan. The other way round, an edit landing between a checkout's collect
// and its watch was never seen: the snapshot was taken, and no event came.
func TestScanWatchesBeforeCollecting(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	repo := fixtures.Clean(t, e.root, "watched")

	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.Coll = e.c
	d.Quiet, d.MaxWait, d.BackstopEvery = 150*time.Millisecond, time.Second, 0
	var mu sync.Mutex
	collects, unwatched := 0, 0
	now := e.c.Now
	e.c.Now = func() time.Time {
		d.mu.Lock()
		watched := len(d.dirOwners[repo]) > 0 && d.byPath[repo] != nil && d.byPath[repo].treeOK
		d.mu.Unlock()
		mu.Lock()
		collects++
		if !watched {
			unwatched++
		}
		mu.Unlock()
		return now()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "watched") != nil })
	d.requestFull() // a rescan rebuilds every watch: same rule
	waitFor(t, "rescan", func() bool { mu.Lock(); defer mu.Unlock(); return collects >= 2 })
	mu.Lock()
	defer mu.Unlock()
	if unwatched > 0 {
		t.Errorf("%d of %d collects ran before the checkout was watched", unwatched, collects)
	}
}

func TestReportDeniedWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	d := &Daemon{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	d.reportDenied([]string{"/a"})
	d.reportDenied([]string{"/a"})
	if n := strings.Count(buf.String(), "can't read tracked folder"); n != 1 {
		t.Errorf("warned %d times, want 1:\n%s", n, buf.String())
	}
	d.reportDenied(nil)
	if !strings.Contains(buf.String(), "tracked folder readable again") {
		t.Errorf("no note when access returned:\n%s", buf.String())
	}
}
