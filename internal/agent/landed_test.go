package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func landedTombs(t *testing.T, st *Store) map[string]bool {
	t.Helper()
	items, err := st.Pending(1000)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, it := range items {
		if tb := it.Item.Tombstone; tb != nil && tb.Reason == proto.TombDeleted {
			m[tb.CheckoutKey] = tb.Landed
		}
	}
	return m
}

// worktreeScenario makes a main repo and a linked worktree on branch "feat"
// with staged work, and scans so the agent's last snapshot of it is dirty.
func worktreeScenario(t *testing.T) (e *env, main, wt, key string) {
	t.Helper()
	e = setup(t, proto.PrivacyMeta)
	main = fixtures.Clean(t, e.root, "app")
	wt = filepath.Join(e.root, "app-wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "feat", wt)
	fixtures.Write(t, filepath.Join(wt, "feature.txt"), "work\n")
	fixtures.Git(t, wt, "add", "feature.txt")
	for _, r := range e.scan(t).Results {
		if r.Snapshot != nil && r.Snapshot.DisplayPath == wt {
			key = r.Key
			if !r.Snapshot.Counts.Dirty() {
				t.Fatal("worktree snapshot should be dirty")
			}
		}
	}
	if key == "" {
		t.Fatal("worktree not found")
	}
	_ = e.st.Ack(1 << 40)
	return
}

// prune removes the worktree and its branch, as prune-merged-worktrees.sh does.
func prune(t *testing.T, main, wt string) {
	t.Helper()
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	fixtures.Git(t, main, "branch", "-D", "feat")
}

// Committed, merged and pruned before the agent saw the clean state: the
// tombstone says the work landed.
func TestVanishedWorktreeWhoseBranchLanded(t *testing.T) {
	e, main, wt, key := worktreeScenario(t)
	fixtures.Git(t, wt, "commit", "-qm", "feature")
	fixtures.Git(t, main, "merge", "-q", "--ff-only", "feat")
	prune(t, main, wt)
	e.scan(t)
	if tb := landedTombs(t, e.st); len(tb) != 1 || !tb[key] {
		t.Fatalf("tombstones %v, want %s landed", tb, key)
	}
}

// Same, with a real merge commit and the branch left in place.
func TestVanishedWorktreeMergedBranchKept(t *testing.T) {
	e, main, wt, key := worktreeScenario(t)
	fixtures.Git(t, wt, "commit", "-qm", "feature")
	fixtures.Commit(t, main, "other.txt", "main moves on")
	fixtures.Git(t, main, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	e.scan(t)
	if tb := landedTombs(t, e.st); !tb[key] {
		t.Fatalf("tombstones %v, want %s landed", tb, key)
	}
}

// The snapshot was taken mid-rebase (HEAD detached, branch only in the
// rebase state), then the rebase finished and the branch was merged.
func TestVanishedWorktreeSnapshotMidRebase(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, e.root, "app")
	wt := filepath.Join(e.root, "app-wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "feat", wt)
	fixtures.Write(t, filepath.Join(wt, "README.md"), "feature\n")
	fixtures.Write(t, filepath.Join(wt, "feature.txt"), "work\n")
	fixtures.Git(t, wt, "add", ".")
	fixtures.Git(t, wt, "commit", "-qm", "feature")
	fixtures.Write(t, filepath.Join(main, "README.md"), "main\n")
	fixtures.Git(t, main, "commit", "-qam", "main")
	if fixtures.GitMayFail(t, wt, "rebase", "main") == nil {
		t.Fatal("expected a rebase conflict")
	}
	var key string
	for _, r := range e.scan(t).Results {
		if r.Snapshot != nil && r.Snapshot.DisplayPath == wt {
			key = r.Key
			if r.Snapshot.Op != "rebase" || r.Snapshot.OpBranch != "feat" || r.Snapshot.Head.Branch != "" {
				t.Fatalf("op %q op_branch %q branch %q", r.Snapshot.Op, r.Snapshot.OpBranch, r.Snapshot.Head.Branch)
			}
		}
	}
	_ = e.st.Ack(1 << 40)

	fixtures.Write(t, filepath.Join(wt, "README.md"), "resolved\n")
	fixtures.Git(t, wt, "add", "README.md")
	fixtures.Git(t, wt, "-c", "core.editor=true", "rebase", "--continue")
	fixtures.Git(t, main, "merge", "-q", "--ff-only", "feat")
	prune(t, main, wt)
	e.scan(t)
	if tb := landedTombs(t, e.st); !tb[key] {
		t.Fatalf("tombstones %v, want %s landed", tb, key)
	}
}

// Staged work thrown away with the worktree: still an alert.
func TestVanishedWorktreeWithUncommittedWork(t *testing.T) {
	e, main, wt, key := worktreeScenario(t)
	os.RemoveAll(wt)
	fixtures.Git(t, main, "worktree", "prune")
	e.scan(t)
	if tb := landedTombs(t, e.st); len(tb) != 1 || tb[key] {
		t.Fatalf("tombstones %v, want %s not landed", tb, key)
	}
}

// The branch landed, but before the dirty snapshot: the changes on top of it
// were never committed, so they're lost.
func TestVanishedWorktreeLandedBeforeTheWork(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, e.root, "app")
	wt := filepath.Join(e.root, "app-wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "feat", wt)
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z")
	fixtures.Commit(t, wt, "feature.txt", "feature")
	fixtures.Git(t, main, "merge", "-q", "--ff-only", "feat")
	os.Unsetenv("GIT_COMMITTER_DATE")
	fixtures.Write(t, filepath.Join(wt, "more.txt"), "unsaved\n")
	var key string
	for _, r := range e.scan(t).Results {
		if r.Snapshot != nil && r.Snapshot.DisplayPath == wt {
			key = r.Key
		}
	}
	_ = e.st.Ack(1 << 40)
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	e.scan(t)
	if tb := landedTombs(t, e.st); len(tb) != 1 || tb[key] {
		t.Fatalf("tombstones %v, want %s not landed", tb, key)
	}
}

// workRows is how many worktrees the agent keeps file IDs for.
func workRows(t *testing.T, st *Store) (n int) {
	t.Helper()
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM worktree_work`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

// Only part of the work was committed and merged: the rest is lost, though the
// branch landed with a newer commit.
func TestVanishedWorktreePartlyLanded(t *testing.T) {
	e, main, wt, key := worktreeScenario(t)
	fixtures.Write(t, filepath.Join(wt, "notes.txt"), "never committed\n")
	e.scan(t)
	_ = e.st.Ack(1 << 40)
	fixtures.Git(t, wt, "commit", "-qm", "feature") // feature.txt only
	fixtures.Git(t, main, "merge", "-q", "--ff-only", "feat")
	prune(t, main, wt)
	e.scan(t)
	if tb := landedTombs(t, e.st); len(tb) != 1 || tb[key] {
		t.Fatalf("tombstones %v, want %s not landed", tb, key)
	}
}

// A worktree without a branch is removed, and its files are committed from
// elsewhere afterwards: the alert is taken back once they reach main, not before.
func TestVanishedWorktreeLandsLater(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, e.root, "app")
	wt := filepath.Join(e.root, "wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "--detach", wt)
	work := map[string]string{"README.md": "changed\n", "dir/new file é.txt": "new\n"}
	for f, s := range work {
		fixtures.Write(t, filepath.Join(wt, f), s)
	}
	e.scan(t)
	_ = e.st.Ack(1 << 40)
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	e.scan(t)
	tb := landedTombs(t, e.st)
	if len(tb) != 1 {
		t.Fatalf("tombstones %v, want one", tb)
	}
	for _, landed := range tb {
		if landed {
			t.Fatal("landed before anything was committed")
		}
	}

	commit := func(f string) map[string]bool {
		t.Helper()
		_ = e.st.Ack(1 << 40)
		fixtures.Write(t, filepath.Join(main, f), work[f])
		fixtures.Git(t, main, "add", ".")
		fixtures.Git(t, main, "commit", "-qm", f)
		e.scan(t)
		return landedTombs(t, e.st)
	}
	if tb := commit("README.md"); len(tb) != 0 {
		t.Fatalf("half the work landed: %v", tb)
	}
	fixtures.Git(t, main, "checkout", "-qb", "other")
	if tb := commit("dir/new file é.txt"); len(tb) != 0 {
		t.Fatalf("not on main yet: %v", tb)
	}
	_ = e.st.Ack(1 << 40)
	fixtures.Git(t, main, "checkout", "-q", "main")
	fixtures.Git(t, main, "merge", "-q", "--no-ff", "-m", "merge", "other")
	e.scan(t)
	tb = landedTombs(t, e.st)
	if len(tb) != 1 {
		t.Fatalf("tombstones %v, want one, landed", tb)
	}
	for _, landed := range tb {
		if !landed {
			t.Fatal("not landed")
		}
	}
	if n := workRows(t, e.st); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// The same path landed with other content: that isn't this work.
func TestVanishedWorktreeOtherContent(t *testing.T) {
	e, main, wt, key := worktreeScenario(t)
	prune(t, main, wt)
	fixtures.Write(t, filepath.Join(main, "feature.txt"), "something else\n")
	fixtures.Git(t, main, "add", ".")
	fixtures.Git(t, main, "commit", "-qm", "feature")
	e.scan(t)
	if tb := landedTombs(t, e.st); len(tb) != 1 || tb[key] {
		t.Fatalf("tombstones %v, want %s not landed", tb, key)
	}
}

// What the agent keeps is bounded: nothing for main checkouts or clean
// worktrees, nothing it can't vouch for, and nothing older than a week.
func TestWorktreeWorkIsBounded(t *testing.T) {
	e, main, wt, _ := worktreeScenario(t)
	fixtures.Write(t, filepath.Join(main, "wip.txt"), "wip\n")
	e.scan(t)
	if n := workRows(t, e.st); n != 1 {
		t.Fatalf("%d rows, want the dirty worktree's only", n)
	}
	fixtures.Write(t, filepath.Join(wt, "feature.txt"), "edited after git add\n")
	e.scan(t)
	if n := workRows(t, e.st); n != 0 {
		t.Fatalf("%d rows for a file with two versions", n)
	}
	fixtures.Git(t, wt, "add", ".")
	e.scan(t)
	fixtures.Git(t, wt, "commit", "-qm", "feature")
	e.scan(t)
	if n := workRows(t, e.st); n != 0 {
		t.Fatalf("%d rows for a clean worktree", n)
	}
	fixtures.Write(t, filepath.Join(wt, "feature.txt"), "lost\n")
	e.scan(t)
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	e.scan(t)
	if n := workRows(t, e.st); n != 1 {
		t.Fatalf("%d rows, want the lost worktree's", n)
	}
	if _, err := e.st.db.Exec(`UPDATE worktree_work SET lost_at = lost_at - 8*24*3600`); err != nil {
		t.Fatal(err)
	}
	fixtures.Git(t, main, "worktree", "add", "-q", wt, "feat")
	e.scan(t)
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	e.scan(t)
	if n := workRows(t, e.st); n != 0 {
		t.Fatalf("%d rows after a week", n)
	}
}

// BenchmarkTrackWork: what keeping file IDs adds to collecting a worktree
// with 25 dirty files, when one of them changed and when none did.
func BenchmarkTrackWork(b *testing.B) {
	dir := b.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		b.Fatal(string(out))
	}
	st, err := OpenStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	c, err := NewCollector(st)
	if err != nil {
		b.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for i := range 25 {
		p := filepath.Join(dir, fmt.Sprintf("f%d.go", i))
		if err := os.WriteFile(p, bytes.Repeat([]byte("line of code\n"), 1500), 0o644); err != nil {
			b.Fatal(err)
		}
		_ = os.Chtimes(p, old, old)
	}
	s, err := gitx.GetStatus(context.Background(), dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("status", func(b *testing.B) {
		for b.Loop() {
			_, _ = gitx.GetStatus(context.Background(), dir)
		}
	})
	c.trackWork(context.Background(), dir, "k", s.Entries)
	b.Run("unchanged", func(b *testing.B) {
		for b.Loop() {
			c.trackWork(context.Background(), dir, "k", s.Entries)
		}
	})
	b.Run("one-changed", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			at := old.Add(time.Duration(i+1) * time.Millisecond)
			_ = os.Chtimes(filepath.Join(dir, "f0.go"), at, at)
			c.trackWork(context.Background(), dir, "k", s.Entries)
		}
	})
	var n int
	_ = st.db.QueryRow(`SELECT LENGTH(files) FROM worktree_work`).Scan(&n)
	b.Logf("stored: %d bytes", n)
}
