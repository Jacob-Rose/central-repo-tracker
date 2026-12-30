package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func startDaemon(t *testing.T, e *env) *Daemon {
	t.Helper()
	return startDaemonLog(t, e, io.Discard)
}

func startDaemonLog(t *testing.T, e *env, log io.Writer) *Daemon {
	t.Helper()
	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(log, nil)))
	d.Coll = e.c
	d.Quiet, d.MaxWait, d.BackstopEvery = 150*time.Millisecond, time.Second, 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return d
}

// A directory deleted and created again (switching branches does this) is
// watched again: the kernel dropped the old watch with the old directory.
func TestRecreatedDirIsWatchedAgain(t *testing.T) {
	e := setup(t, proto.PrivacyPaths)
	repo := fixtures.Clean(t, e.root, "watched")
	src := filepath.Join(repo, "src")
	fixtures.Write(t, filepath.Join(src, "a.go"), "package a\n")
	startDaemon(t, e)
	untracked := func(n int) func() bool {
		return func() bool {
			s := pendingFor(t, e.st, "watched")
			return s != nil && s.Counts.Untracked == n
		}
	}
	waitFor(t, "initial scan", untracked(1))
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "delete", untracked(0))
	os.MkdirAll(src, 0o755)
	time.Sleep(700 * time.Millisecond)
	fixtures.Write(t, filepath.Join(src, "b.go"), "package b\n")
	waitFor(t, "file in recreated dir", untracked(1))
}

type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncLog) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (d *Daemon) watchState(path string) *watched {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.byPath[path]
}

// tombstoned reports whether some checkout was reported deleted.
func tombstoned(t *testing.T, st *Store) bool {
	t.Helper()
	items, err := st.Pending(1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Item.Tombstone != nil {
			return true
		}
	}
	return false
}

// Adding and removing a worktree leaves other repositories, and the
// repository's other worktrees, alone: neither watched anew nor collected.
func TestWorktreeChangeRescansOnlyWhatChanged(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "outside"
		if nested {
			name = "nested" // Claude Code: .claude/worktrees/<name>
		}
		t.Run(name, func(t *testing.T) {
			e := setup(t, proto.PrivacyMeta)
			repo := fixtures.Clean(t, e.root, "repo")
			other := fixtures.Clean(t, e.root, "other")
			base := realPath(t.TempDir())
			if nested {
				base = filepath.Join(repo, ".claude", "worktrees")
			}
			sib, wt := filepath.Join(base, "sibling"), filepath.Join(base, "agent")
			fixtures.Git(t, repo, "worktree", "add", "-q", "-b", "sib", sib)

			var log syncLog
			d := startDaemonLog(t, e, &log)
			waitFor(t, "initial scan", func() bool { return strings.Contains(log.String(), "scan complete") })
			wOther, wSib := d.watchState(other), d.watchState(sib)
			if wOther == nil || wSib == nil {
				t.Fatal("not watched after the initial scan")
			}

			fixtures.Git(t, repo, "worktree", "add", "-q", "-b", "claude/try", wt)
			waitFor(t, "new worktree", func() bool { return d.watchState(wt) != nil && pendingFor(t, e.st, "agent") != nil })
			// It is really watched, not just known.
			fixtures.Write(t, filepath.Join(wt, "new.txt"), "x\n")
			waitFor(t, "edit in the new worktree", func() bool {
				s := pendingFor(t, e.st, "agent")
				return s != nil && s.Counts.Untracked == 1
			})
			fixtures.Git(t, repo, "worktree", "remove", "--force", wt)
			waitFor(t, "removal", func() bool { return d.watchState(wt) == nil && tombstoned(t, e.st) })

			if d.watchState(other) != wOther || d.watchState(sib) != wSib {
				t.Error("an unaffected checkout was watched anew")
			}
			if n := strings.Count(log.String(), "scan complete"); n != 1 {
				t.Errorf("%d full scans, want only the initial one", n)
			}
			for _, m := range regexp.MustCompile(` collected=(\d+)`).FindAllStringSubmatch(log.String(), -1) {
				if m[1] > "2" { // the worktree, and the checkout it is nested in
					t.Errorf("a rescan collected %s of 4 checkouts", m[1])
				}
			}
			// The untouched ones still report changes.
			for path, name := range map[string]string{other: "other", sib: "sibling"} {
				fixtures.Write(t, filepath.Join(path, "later.txt"), "x\n")
				waitFor(t, "edit in "+name, func() bool {
					s := pendingFor(t, e.st, name)
					return s != nil && s.Counts.Untracked == 1
				})
			}
		})
	}
}

// A repository replaced by another at the same path is watched afresh.
func TestReplacedRepoIsWatchedAgain(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	repo := fixtures.Clean(t, e.root, "repo")
	d := startDaemon(t, e)
	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "repo") != nil && d.watchState(repo) != nil })
	old := d.watchState(repo)
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	fixtures.Clean(t, e.root, "repo")
	waitFor(t, "rewatch", func() bool { w := d.watchState(repo); return w != nil && w != old })
	time.Sleep(500 * time.Millisecond)
	fixtures.Write(t, filepath.Join(repo, "new.txt"), "x\n")
	waitFor(t, "edit in the new clone", func() bool {
		s := pendingFor(t, e.st, "repo")
		return s != nil && s.Counts.Untracked == 1
	})
}

// A folder of repositories moved within a root: gone there, watched here.
func TestMovedFolderIsFollowed(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	repo := fixtures.Clean(t, filepath.Join(e.root, "a"), "repo")
	d := startDaemon(t, e)
	waitFor(t, "initial scan", func() bool { return pendingFor(t, e.st, "repo") != nil && d.watchState(repo) != nil })
	if err := os.Rename(filepath.Join(e.root, "a"), filepath.Join(e.root, "b")); err != nil {
		t.Fatal(err)
	}
	now := filepath.Join(e.root, "b", "repo")
	waitFor(t, "move", func() bool { return d.watchState(now) != nil && d.watchState(repo) == nil })
	time.Sleep(500 * time.Millisecond)
	fixtures.Write(t, filepath.Join(now, "new.txt"), "x\n")
	waitFor(t, "edit after the move", func() bool {
		s := pendingFor(t, e.st, "repo")
		return s != nil && s.Counts.Untracked == 1
	})
}
