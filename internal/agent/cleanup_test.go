package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func keysByName(t *testing.T, rep *ScanReport) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, r := range rep.Results {
		if r.Snapshot != nil {
			m[r.Snapshot.Name] = r.Key
		}
	}
	return m
}

func tombstones(t *testing.T, st *Store) map[string]proto.TombstoneReason {
	t.Helper()
	items, err := st.Pending(1000)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]proto.TombstoneReason{}
	for _, it := range items {
		if it.Item.Tombstone != nil {
			m[it.Item.Tombstone.CheckoutKey] = it.Item.Tombstone.Reason
		}
	}
	return m
}

func TestMissingFixedRootIsDeletedNotOffline(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	other := realPath(t.TempDir())
	sub := filepath.Join(other, "proj")
	fixtures.Clean(t, sub, "beta")
	e.st.AddRoot(Root{Path: sub, Privacy: proto.PrivacyMeta})
	key := keysByName(t, e.scan(t))["beta"]
	_ = e.st.Ack(1 << 40)

	os.RemoveAll(sub)
	rep := e.scan(t)
	if len(rep.Discovery.Gone) != 1 || len(rep.Discovery.Offline) != 0 {
		t.Fatalf("gone %v offline %v", rep.Discovery.Gone, rep.Discovery.Offline)
	}
	if tb := tombstones(t, e.st); tb[key] != proto.TombDeleted {
		t.Fatalf("tombstones %v", tb)
	}
}

func TestRemovedRootWithdrawsItsCheckouts(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	other := realPath(t.TempDir())
	fixtures.Clean(t, other, "gamma")
	e.st.AddRoot(Root{Path: other, Privacy: proto.PrivacyMeta})
	key := keysByName(t, e.scan(t))["gamma"]
	_ = e.st.Ack(1 << 40)

	e.st.RemoveRoot(other)
	e.scan(t)
	if tb := tombstones(t, e.st); tb[key] != proto.TombDeleted {
		t.Fatalf("tombstones %v", tb)
	}
}

func TestIgnoredRepoIsWithdrawn(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	d := fixtures.Clean(t, e.root, "delta")
	key := keysByName(t, e.scan(t))["delta"]
	_ = e.st.Ack(1 << 40)

	e.st.SetOverride(d, proto.PrivacyOff)
	c, _ := NewCollector(e.st)
	c.Resolve = nil
	e.c = c
	e.scan(t)
	if tb := tombstones(t, e.st); tb[key] != proto.TombDeleted {
		t.Fatalf("tombstones %v", tb)
	}
	_ = e.st.Ack(1 << 40)
	if rep := e.scan(t); rep.Queued != 0 {
		t.Errorf("withdrawn twice: %d", rep.Queued)
	}
}

func TestRootMaybeOffline(t *testing.T) {
	vol := realPath(t.TempDir())
	fixtures.Write(t, filepath.Join(vol, volumeMarker), `{"uuid":"u1"}`)
	r := Root{Path: filepath.Join(vol, "code"), VolumeUUID: "u1", VolumeRoot: vol}
	if RootMaybeOffline(r) {
		t.Error("drive plugged in, folder missing: gone, not offline")
	}
	r.VolumeUUID = "other"
	if !RootMaybeOffline(r) {
		t.Error("a different drive at that mount point: offline")
	}
	if runtimeGOOS() == "linux" {
		if !RootMaybeOffline(Root{Path: "/run/media/me/DRIVE/code"}) || RootMaybeOffline(Root{Path: "/home/me/code"}) {
			t.Error("path heuristics")
		}
	}
}

// Several workspaces of the same history on one machine (a main checkout,
// its linked worktrees, another clone) are separate checkouts: removing one
// withdraws only that one, and a new clone never inherits a removed one.
func TestSharedHistoryWorkspacesAreIndependent(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, filepath.Join(e.root, "a"), "app")
	wt1 := filepath.Join(e.root, "a", "app-wt1")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "one", wt1)
	wt2 := filepath.Join(realPath(t.TempDir()), "app-wt2") // outside the roots
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "two", wt2)
	clone := filepath.Join(e.root, "b", "app")
	os.MkdirAll(filepath.Dir(clone), 0o755)
	fixtures.Git(t, e.root, "clone", "-q", main, clone)

	byPath := func(rep *ScanReport) map[string]string {
		m := map[string]string{}
		for _, r := range rep.Results {
			if r.Snapshot != nil {
				m[r.Snapshot.DisplayPath] = r.Key
			}
		}
		return m
	}
	keys := byPath(e.scan(t))
	if len(keys) != 4 {
		t.Fatalf("want 4 checkouts, got %v", keys)
	}
	_ = e.st.Ack(1 << 40)

	// The second clone is deleted: only it goes.
	os.RemoveAll(clone)
	rep := e.scan(t)
	if tb := tombstones(t, e.st); len(tb) != 1 || tb[keys[clone]] != proto.TombDeleted {
		t.Fatalf("tombstones %v, want only %s", tb, keys[clone])
	}
	if got := byPath(rep); len(got) != 3 || got[main] != keys[main] || got[wt1] != keys[wt1] || got[wt2] != keys[wt2] {
		t.Fatalf("after deleting the clone: %v", got)
	}
	_ = e.st.Ack(1 << 40)

	// A worktree is removed: only it goes; the other and the main stay.
	fixtures.Git(t, main, "worktree", "remove", "--force", wt1)
	rep = e.scan(t)
	if tb := tombstones(t, e.st); len(tb) != 1 || tb[keys[wt1]] != proto.TombDeleted {
		t.Fatalf("tombstones %v, want only %s", tb, keys[wt1])
	}
	if got := byPath(rep); len(got) != 2 || got[main] != keys[main] || got[wt2] != keys[wt2] {
		t.Fatalf("after removing a worktree: %v", got)
	}
	_ = e.st.Ack(1 << 40)

	// Cloned again, same name, elsewhere: a new checkout, not the old one.
	again := filepath.Join(e.root, "c", "app")
	os.MkdirAll(filepath.Dir(again), 0o755)
	fixtures.Git(t, e.root, "clone", "-q", main, again)
	if k := byPath(e.scan(t))[again]; k == "" || k == keys[clone] {
		t.Fatalf("new clone key %q (old clone had %q)", k, keys[clone])
	}
}
