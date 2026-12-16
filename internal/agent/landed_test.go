package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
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
