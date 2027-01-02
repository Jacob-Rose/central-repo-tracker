package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// dualBoot is two devices tracking one drive that holds the repo "app".
type dualBoot struct {
	*harness
	t              *testing.T
	drive, app     string
	linux, windows *device
}

func newDualBoot(t *testing.T) *dualBoot {
	h := newHarness(t)
	drive, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(drive, ".repo-tracker-volume"), []byte(`{"uuid":"drive"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.SharedKeysForTest(drive))
	b := &dualBoot{harness: h, t: t, drive: drive, app: fixtures.Clean(t, drive, "app")}
	fixtures.Git(t, b.app, "remote", "add", "origin", "git@github.com:me/app.git")
	b.linux, b.windows = h.device("linux", proto.PrivacyMeta), h.device("windows", proto.PrivacyMeta)
	h.srv.DB.Exec(`UPDATE devices SET name = 'linux' WHERE id = ?`, b.linux.cl.DeviceID)
	h.srv.DB.Exec(`UPDATE devices SET name = 'windows' WHERE id = ?`, b.windows.cl.DeviceID)
	for _, d := range []*device{b.linux, b.windows} {
		if err := d.st.AddRoot(agent.Root{Path: drive, Privacy: proto.PrivacyMeta}); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// boot syncs one of the systems, some time after whatever happened before.
func (b *dualBoot) boot(d *device) {
	b.t.Helper()
	if _, err := b.srv.DB.Exec(`UPDATE checkouts SET observed_at = observed_at - 100, updated_at = updated_at - 100`); err != nil {
		b.t.Fatal(err)
	}
	d.sync(b.t)
	d.sync(b.t) // what the server asked to have collected again
}

func (b *dualBoot) copies() []*Checkout {
	b.t.Helper()
	cos, err := b.srv.loadCheckouts(context.Background(), 0, false)
	if err != nil {
		b.t.Fatal(err)
	}
	return cos
}

// one is the only copy there should be.
func (b *dualBoot) one(from string, dirty bool) *Checkout {
	b.t.Helper()
	cos := b.copies()
	if len(cos) != 1 {
		b.t.Fatalf("%d copies, want 1", len(cos))
	}
	if c := cos[0]; c.DeviceName != from || c.Snap.Counts.Dirty() != dirty {
		b.t.Fatalf("copy from %s, dirty %v; want %s, %v", c.DeviceName, c.Snap.Counts.Dirty(), from, dirty)
	}
	return cos[0]
}

func TestSharedCopyNewestReportWins(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	wip := filepath.Join(b.app, "wip.txt")
	fixtures.Write(t, wip, "work")
	b.boot(b.linux)
	first := b.one("linux", true)

	// Finished on the other system: nothing is left to do on either.
	fixtures.Commit(t, b.app, "wip.txt", "done")
	b.boot(b.windows)
	c := b.one("windows", false)
	if len(c.SharedWith) != 1 || c.SharedWith[0].Name != "linux" {
		t.Errorf("shared with %+v, want linux", c.SharedWith)
	}
	if c.subjectID() != first.subjectID() {
		t.Error("attention items would be raised again when another system reports")
	}

	// Back on the first, which finds new work.
	fixtures.Write(t, filepath.Join(b.app, "more.txt"), "x")
	b.boot(b.linux)
	b.one("linux", true)

	page := b.get(b.login(), "/")
	if !strings.Contains(page, "linux") || !strings.Contains(page, "windows") {
		t.Error("the dashboard should name both systems")
	}
}

// The state goes back to exactly what a system reported last, so that system
// has no change of its own to send: the server has to ask.
func TestSharedCopyBackToEarlierState(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	b.boot(b.linux)
	b.one("linux", false)
	wip := filepath.Join(b.app, "wip.txt")
	fixtures.Write(t, wip, "work")
	b.boot(b.windows)
	b.one("windows", true)
	if err := os.Remove(wip); err != nil {
		t.Fatal(err)
	}
	b.boot(b.linux)
	b.one("linux", false)
}

func TestSharedCopyDeletedOrUntracked(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	fixtures.Write(t, filepath.Join(b.app, "wip.txt"), "work")
	b.boot(b.linux)
	b.boot(b.windows)
	b.one("windows", true)

	// Windows stops tracking the drive: Linux still has the copy.
	if _, err := b.windows.st.RemoveRoot(b.drive); err != nil {
		t.Fatal(err)
	}
	b.boot(b.windows)
	b.one("linux", true)

	// Tracked again, then deleted from the drive: gone for Linux too.
	if err := b.windows.st.AddRoot(agent.Root{Path: b.drive, Privacy: proto.PrivacyMeta}); err != nil {
		t.Fatal(err)
	}
	b.boot(b.windows)
	b.one("windows", true)
	if err := os.RemoveAll(b.app); err != nil {
		t.Fatal(err)
	}
	b.boot(b.windows)
	if cos := b.copies(); len(cos) != 0 {
		t.Errorf("deleted from the drive, but %s still shows it", cos[0].DeviceName)
	}
}

// Worktrees off the drive belong to one system each, but are listed under the
// one shared copy.
func TestSharedCopyWorktreesNest(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	fixtures.Git(t, b.app, "worktree", "add", "-q", "-b", "side", filepath.Join(t.TempDir(), "side"))
	b.boot(b.linux)
	b.boot(b.windows)
	top := nest(b.copies())
	if len(top) != 1 {
		t.Fatalf("%d top-level copies, want 1", len(top))
	}
	var devs []string
	for _, c := range top[0].Children {
		devs = append(devs, c.DeviceName)
	}
	slices.Sort(devs)
	if !slices.Equal(devs, []string{"linux", "windows"}) {
		t.Errorf("worktrees of %v under the shared copy, want both systems'", devs)
	}
}

// A system that hasn't been booted for weeks isn't sitting on unfinished
// work that the other one can see.
func TestSharedCopyStaleDevice(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	b.boot(b.windows)
	fixtures.Write(t, filepath.Join(b.app, "wip.txt"), "work")
	b.boot(b.windows)
	b.boot(b.linux)
	b.one("linux", true)
	stale := func() bool {
		items, err := b.srv.evaluate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(items, func(i Item) bool { return i.Rule == "device_stale_work" })
	}
	const old = 30 * 24 * 3600
	b.srv.DB.Exec(`UPDATE devices SET last_seen = last_seen - ? WHERE name = 'linux'`, old)
	if stale() || b.one("linux", true).DeviceStale() {
		t.Error("linux raised as stale while windows still sees the copy")
	}
	b.srv.DB.Exec(`UPDATE devices SET last_seen = last_seen - ? WHERE name = 'windows'`, old)
	if !stale() {
		t.Error("no system has been seen for weeks, and nothing says so")
	}
}

// A drive that goes between two people: each keeps their own copy, and
// neither's report stands in for the other's.
func TestSharedDriveBetweenUsers(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	ann := b.addUser("ann", RoleMember)
	b.srv.DB.Exec(`UPDATE devices SET user_id = ? WHERE name = 'windows'`, ann)
	fixtures.Write(t, filepath.Join(b.app, "wip.txt"), "work")
	b.boot(b.linux)
	fixtures.Commit(t, b.app, "wip.txt", "done")
	b.boot(b.windows)
	cos := b.copies()
	if len(cos) != 2 {
		t.Fatalf("%d copies, want one for each person", len(cos))
	}
	for _, c := range cos {
		if len(c.SharedWith) != 0 || c.Snap.Counts.Dirty() != (c.DeviceName == "linux") {
			t.Errorf("%s: dirty %v, shared with %+v", c.DeviceName, c.Snap.Counts.Dirty(), c.SharedWith)
		}
	}
	if out, err := b.srv.sharedOutdated(context.Background(), b.linux.cl.DeviceID); err != nil || len(out) != 0 {
		t.Errorf("one person's report made the server ask the other's device again: %v %v", out, err)
	}
}

// Other members see a dual boot's copy once too, as last reported, and not at
// all once it's deleted from the drive.
func TestSharedCopyInOrgView(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	bob := &User{ID: b.addUser("bob", RoleMember), Role: RoleMember, Team: true}
	ann := b.addUser("ann", RoleMember)
	b.srv.DB.Exec(`UPDATE devices SET user_id = ?`, ann)
	fixtures.Git(t, b.app, "worktree", "add", "-q", "-b", "side", filepath.Join(t.TempDir(), "side"))
	fixtures.Write(t, filepath.Join(b.app, "wip.txt"), "work")
	b.boot(b.linux)
	b.srv.DB.Exec(`UPDATE repos SET org = 1`)
	fixtures.Commit(t, b.app, "wip.txt", "done")
	b.boot(b.windows)
	mains := func() (out []*copyRow) {
		t.Helper()
		all, err := b.srv.sharedCopies(withViewer(context.Background(), bob), 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range all {
			if !c.Worktree {
				out = append(out, c)
			} else if c.main == c {
				t.Errorf("%s's worktree isn't linked to the shared copy", c.Device)
			}
		}
		return out
	}
	got := mains()
	if len(got) != 1 || got[0].Device != "windows" || got[0].snap.Counts.Dirty() ||
		len(got[0].SharedWith) != 1 || got[0].SharedWith[0].Name != "linux" {
		t.Fatalf("bob sees %d copies, want windows' clean one, shared with linux", len(got))
	}
	// A private device's report stays private; the other's still shows.
	b.srv.DB.Exec(`UPDATE devices SET private = 1 WHERE name = 'windows'`)
	if got := mains(); len(got) != 1 || got[0].Device != "linux" || len(got[0].SharedWith) != 0 {
		t.Error("the private device shows, or hides the shared one")
	}
	b.srv.DB.Exec(`UPDATE devices SET private = 0`)
	b.srv.DB.Exec(`UPDATE checkouts SET status = 'deleted', gone = 1 WHERE kind = 'main' AND device_id = ?`, b.windows.cl.DeviceID)
	all, err := b.srv.sharedCopies(withViewer(context.Background(), bob), 0)
	if err != nil || slices.ContainsFunc(all, func(c *copyRow) bool { return !c.Worktree }) {
		t.Errorf("a copy deleted from the drive still shows to others (%v)", err)
	}
}

// A worktree only Windows can read, on a branch in the .git both share: what
// Linux does to the branch shows on it, and what Windows does later wins.
func TestSharedRepoRefreshesOtherSystemsWorktree(t *testing.T) {
	// Not parallel: swaps the agent's shared-drive keys (SharedKeysForTest).
	b := newDualBoot(t)
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	fixtures.Git(t, b.app, "init", "-q", "--bare", remote)
	fixtures.Git(t, b.app, "config", "url."+remote+".insteadOf", "git@github.com:me/app.git")
	fixtures.Git(t, b.app, "push", "-qu", "origin", "main")
	fixtures.Git(t, b.app, "remote", "set-head", "origin", "main")
	side := filepath.Join(t.TempDir(), "side")
	fixtures.Git(t, b.app, "worktree", "add", "-q", "-b", "side", side)
	fixtures.Write(t, filepath.Join(side, "wip.txt"), "work")

	// boot, except that Linux can't see Windows' worktree.
	linux := func() {
		b.boot(b.linux)
		b.srv.DB.Exec(`DELETE FROM checkouts WHERE kind = 'linked-worktree' AND device_id = ?`, b.linux.cl.DeviceID)
	}
	worktree := func() *Checkout {
		t.Helper()
		b.srv.DB.Exec(`UPDATE repo_refs SET observed_at = observed_at - 100`) // as boot does checkouts
		b.srv.DB.Exec(`UPDATE checkouts SET observed_at = observed_at - 100, updated_at = updated_at - 100, last_activity = 1`)
		var wt *Checkout
		for _, c := range b.copies() {
			if c.Kind == string(proto.KindLinkedWorktree) {
				wt = c
			}
		}
		if wt == nil || wt.DeviceName != "windows" || !wt.Snap.Counts.Dirty() {
			t.Fatalf("want windows' worktree with its uncommitted file, got %+v", wt)
		}
		// Others are told the same as its owner.
		admin := &User{ID: 1, Role: RoleAdmin}
		rows, err := b.srv.sharedCopies(withViewer(ctx, admin), 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Worktree && (r.snap.Head.OID != wt.Snap.Head.OID || upAhead(&r.snap) != upAhead(&wt.Snap) ||
				proto.NeverPushed(&r.snap, r.hasRemote, r.Base, r.onRemotes) != proto.NeverPushed(&wt.Snap, wt.hasRemote, wt.Base, wt.OnRemotes)) {
				t.Errorf("people sees %+v, its owner %+v", r.snap, wt.Snap)
			}
		}
		return wt
	}
	flagged := func() bool {
		items, err := b.srv.evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(items, func(i Item) bool { return i.Rule == "never_pushed" })
	}

	b.boot(b.windows)
	if wt := worktree(); proto.NeverPushed(&wt.Snap, wt.hasRemote, wt.Base, wt.OnRemotes) || flagged() || len(wt.LocalOnlyBranches()) != 0 {
		t.Error("a branch with no commits of its own is flagged as never pushed")
	}

	fixtures.Git(t, side, "commit", "-q", "--allow-empty", "-m", "side work")
	b.boot(b.windows)
	if wt := worktree(); !proto.NeverPushed(&wt.Snap, wt.hasRemote, wt.Base, wt.OnRemotes) || !flagged() {
		t.Error("a branch with unpushed commits isn't flagged")
	}

	fixtures.Git(t, b.app, "push", "-qu", "origin", "side")
	linux()
	wt := worktree()
	if u := wt.Snap.Upstream; u == nil || u.Remote != "origin" || u.Branch != "side" || u.Ahead != 0 || u.OID != wt.Snap.Head.OID || flagged() {
		t.Errorf("pushed from linux, but the worktree has upstream %+v", u)
	}

	// Back to how Windows last reported it: it has nothing new to send of its
	// own, so the server has to ask.
	fixtures.Git(t, b.app, "branch", "--unset-upstream", "side")
	fixtures.Git(t, b.app, "push", "-q", "origin", ":side")
	b.boot(b.windows)
	if wt := worktree(); wt.Snap.Upstream != nil || !flagged() {
		t.Errorf("unpushed again on windows, but linux's older report wins: %+v", wt.Snap.Upstream)
	}
}

// Branches are reported apart from the rest of a copy, so the system with the
// newest report of the copy needn't have the newest of its branches.
func TestSharedCopyNewestBranches(t *testing.T) {
	t.Parallel()
	row := func(dev string, observed, refsAt int64) *Checkout {
		return &Checkout{DeviceID: dev, SharedKey: "k", Status: "live", ObservedAt: observed,
			Refs: []proto.Branch{{Name: "from-" + dev}}, RefsAt: refsAt, refsFrom: dev}
	}
	got := mergeShared([]*Checkout{row("linux", 20, 5), row("windows", 10, 10)})
	if len(got) != 1 || got[0].DeviceID != "linux" || got[0].Refs[0].Name != "from-windows" || got[0].refsFrom != "windows" {
		t.Fatalf("got %+v, want linux's copy with windows' branches", got[0])
	}
}
