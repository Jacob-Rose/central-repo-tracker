package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

var ctx = context.Background()

type env struct {
	st   *Store
	c    *Collector
	root string
}

func setup(t *testing.T, level proto.PrivacyLevel) *env {
	t.Helper()
	fixtures.Isolate(t)
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	root := realPath(t.TempDir())
	if err := st.AddRoot(Root{Path: root, Privacy: level}); err != nil {
		t.Fatal(err)
	}
	c, err := NewCollector(st)
	if err != nil {
		t.Fatal(err)
	}
	c.Resolve = nil // don't shell out to ssh in tests
	return &env{st: st, c: c, root: root}
}

func (e *env) scan(t *testing.T) *ScanReport {
	t.Helper()
	rep, err := FullScan(ctx, e.st, e.c, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range rep.Errors {
		t.Errorf("collect error: %v", err)
	}
	return rep
}

func byName(rep *ScanReport) map[string]*proto.Snapshot {
	m := map[string]*proto.Snapshot{}
	for _, r := range rep.Results {
		if r.Snapshot != nil {
			m[r.Snapshot.Name] = r.Snapshot
		}
	}
	return m
}

func TestScanSnapshotsAndChangeDetection(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "clean")
	mixed := fixtures.Mixed(t, e.root, "mixed")
	fixtures.Write(t, filepath.Join(mixed, ".env"), "SECRET=1\n")
	fixtures.Stashed(t, e.root, "stashed")

	rep := e.scan(t)
	s := byName(rep)
	if len(s) != 3 {
		t.Fatalf("want 3 checkouts, got %v", s)
	}
	if c := s["clean"]; c.Counts.Dirty() || c.DirtySince != 0 || c.Head.Branch != "main" || len(c.RepoHints.RootCommits) != 1 {
		t.Errorf("clean: %+v", c)
	}
	m := s["mixed"]
	// staged-new, both, renamed = 3 staged; README, both, to-delete = 3 unstaged;
	// 4 untracked + .env redacted.
	want := proto.Counts{Staged: 3, Unstaged: 3, Untracked: 4, Redacted: 1}
	if m.Counts != want {
		t.Errorf("mixed counts %+v want %+v", m.Counts, want)
	}
	if len(m.Files) != 0 {
		t.Errorf("meta level must not send files: %+v", m.Files)
	}
	if m.DirtySince == 0 || m.DirtySince > time.Now().Unix() {
		t.Errorf("dirty_since %d", m.DirtySince)
	}
	if st := s["stashed"].Stash; st == nil || st.Count != 2 || st.OldestAt == 0 {
		t.Errorf("stash %+v", st)
	}
	if rep.Queued != 6 { // 3 snapshots + 3 refs
		t.Errorf("queued %d, want 6", rep.Queued)
	}

	// Nothing changed: nothing queued.
	if rep := e.scan(t); rep.Queued != 0 {
		t.Errorf("unchanged rescan queued %d", rep.Queued)
	}
	if d := e.st.QueueDepth(); d != 6 {
		t.Errorf("queue depth %d", d)
	}

	// dirty_since is stable, and a new change queues exactly one snapshot,
	// replacing the unsent one (coalescing).
	since := m.DirtySince
	fixtures.Write(t, filepath.Join(mixed, "another.txt"), "x")
	rep = e.scan(t)
	if rep.Queued != 1 {
		t.Errorf("one change queued %d", rep.Queued)
	}
	if got := byName(rep)["mixed"].DirtySince; got != since {
		t.Errorf("dirty_since moved %d -> %d", since, got)
	}
	if d := e.st.QueueDepth(); d != 6 {
		t.Errorf("coalescing failed, depth %d", d)
	}
	items, _ := e.st.Pending(100)
	for i := 1; i < len(items); i++ {
		if items[i].Seq <= items[i-1].Seq {
			t.Fatal("outbox not in seq order")
		}
	}
	if err := e.st.Ack(items[len(items)-1].Seq); err != nil || e.st.QueueDepth() != 0 {
		t.Fatalf("ack: %v depth %d", err, e.st.QueueDepth())
	}
}

func TestPathsAndStatsLevels(t *testing.T) {
	e := setup(t, proto.PrivacyStats)
	mixed := fixtures.Mixed(t, e.root, "mixed")
	fixtures.Write(t, filepath.Join(mixed, "id_ed25519"), "key")
	s := byName(e.scan(t))["mixed"]
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	paths := map[string]proto.FileEntry{}
	for _, f := range s.Files {
		paths[f.Path] = f
	}
	if _, ok := paths["id_ed25519"]; ok {
		t.Error("denied path leaked")
	}
	if f := paths["README.md"]; f.Added == nil || *f.Added != 1 {
		t.Errorf("README diffstat: %+v", f)
	}
	if s.Counts.Redacted != 1 {
		t.Errorf("redacted %d", s.Counts.Redacted)
	}

	// Path hashing.
	e.c.Privacy.HashKey = []byte("k")
	s = byName(e.scan(t))["mixed"]
	for _, f := range s.Files {
		if f.Path[:2] != "h:" {
			t.Fatalf("path not hashed: %q", f.Path)
		}
	}
}

func TestPrivacyOffOverride(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "visible")
	secret := fixtures.Clean(t, e.root, "secret")
	if err := e.st.SetOverride(secret, proto.PrivacyOff); err != nil {
		t.Fatal(err)
	}
	e.c, _ = NewCollector(e.st)
	e.c.Resolve = nil
	s := byName(e.scan(t))
	if _, ok := s["secret"]; ok || s["visible"] == nil {
		t.Fatalf("override off not applied: %v", s)
	}
}

func TestWorktreesAndMissing(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	// Worktrees are created next to the main repo, inside the root here, but
	// discovery must also find them via `git worktree list`.
	main, normal, _, _ := fixtures.Worktrees(t, e.root, "app")
	_ = main
	rep := e.scan(t)
	s := byName(rep)
	m := s["app"]
	if m == nil || m.Kind != proto.KindMain {
		t.Fatalf("main: %+v", s)
	}
	agentWt := s["app-wt-agent"]
	if agentWt == nil || agentWt.Kind != proto.KindLinkedWorktree || agentWt.ParentKey != m.CheckoutKey {
		t.Fatalf("agent worktree: %+v (main key %s)", agentWt, m.CheckoutKey)
	}
	if agentWt.Head.Branch != "claude/fix-login" || agentWt.Counts.Unstaged != 1 || agentWt.Worktree.Name == "" {
		t.Errorf("agent worktree state: %+v %+v", agentWt, agentWt.Worktree)
	}
	if l := s["app-wt-locked"]; l == nil || !l.Worktree.Locked {
		t.Errorf("locked: %+v", l)
	}
	if g := s["app-wt-gone"]; g == nil || !g.Worktree.Missing {
		t.Errorf("gone: %+v", g)
	}

	// Agent deletes its worktree directory with work in it: the last known
	// dirty state is reported with Missing set.
	if err := os.RemoveAll(normal); err != nil {
		t.Fatal(err)
	}
	s = byName(e.scan(t))
	if w := s["app-wt-agent"]; w == nil || !w.Worktree.Missing || w.Counts.Unstaged != 1 {
		t.Fatalf("missing dirty worktree: %+v", w)
	}
}

func TestWorktreeOutsideRoots(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, e.root, "proj")
	elsewhere := filepath.Join(t.TempDir(), "agent-sandbox", "wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "codex/task", elsewhere)
	s := byName(e.scan(t))
	if w := s["wt"]; w == nil || w.Head.Branch != "codex/task" || !w.Worktree.Ephemeral {
		t.Fatalf("worktree outside roots not found: %v", s)
	}
}

func TestDeletedAndOfflineTombstones(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	gone := fixtures.Clean(t, e.root, "gone")
	e.scan(t)
	_ = e.st.Ack(1 << 40)
	os.RemoveAll(gone)
	if rep := e.scan(t); rep.Queued != 1 {
		t.Fatalf("deleted: queued %d", rep.Queued)
	}
	items, _ := e.st.Pending(10)
	if len(items) != 1 || items[0].Item.Tombstone == nil || items[0].Item.Tombstone.Reason != proto.TombDeleted {
		t.Fatalf("tombstone: %+v", items)
	}
	_ = e.st.Ack(1 << 40)

	// A root on a removable volume that is unplugged → offline, not deleted.
	vol := realPath(t.TempDir())
	vroot := filepath.Join(vol, "code")
	fixtures.Clean(t, vroot, "usb-repo")
	e.st.AddRoot(Root{Path: vroot, Privacy: proto.PrivacyMeta, VolumeUUID: "u1", VolumeRoot: vol})
	e.scan(t)
	_ = e.st.Ack(1 << 40)
	os.Rename(vol, vol+"-unplugged")
	e.scan(t)
	items, _ = e.st.Pending(10)
	if len(items) != 1 || items[0].Item.Tombstone == nil || items[0].Item.Tombstone.Reason != proto.TombVolumeOffline {
		t.Fatalf("offline tombstone: %+v", items)
	}
	_ = e.st.Ack(1 << 40)
	if rep := e.scan(t); rep.Queued != 0 {
		t.Errorf("offline reported twice")
	}
	// Plugged back in: same key (volume locator), snapshot re-sent.
	os.Rename(vol+"-unplugged", vol)
	rep := e.scan(t)
	if rep.Queued < 1 {
		t.Fatalf("volume back: queued %d", rep.Queued)
	}
}

func TestVolumeLocatorIsPathIndependent(t *testing.T) {
	r1 := Root{VolumeUUID: "abc", VolumeRoot: "/run/media/me/BRIDGE"}
	r2 := Root{VolumeUUID: "abc", VolumeRoot: "/media/other/BRIDGE"}
	a := Locator("/run/media/me/BRIDGE/_REPOS_/x", r1)
	b := Locator("/media/other/BRIDGE/_REPOS_/x", r2)
	if a != b || a != "vol:abc:_REPOS_/x" {
		t.Fatalf("%q vs %q", a, b)
	}
}

func TestDenyPatterns(t *testing.T) {
	p := Privacy{Deny: DefaultDeny}
	for _, path := range []string{".env", "app/.env.local", "certs/server.pem", "id_ed25519.pub", "config/secrets.yaml", "x.tfstate"} {
		if !p.Denied(path) {
			t.Errorf("%s should be denied", path)
		}
	}
	for _, path := range []string{"main.go", "environment.md", "keys.go", "README.md"} {
		if p.Denied(path) {
			t.Errorf("%s should not be denied", path)
		}
	}
}

func TestForeignPath(t *testing.T) {
	for _, tc := range []struct {
		goos, path string
		want       bool
	}{
		{"linux", "/mnt/x/.git/worktrees/dmx/C:/Users/me/Temp/wt", true},
		{"linux", "C:/Users/me/wt", true},
		{"linux", "/home/me/code/wt", false},
		{"linux", "/home/me/a:b/wt", false},
		{"darwin", "/Users/me/wt", false},
		{"windows", "/home/me/code/wt", true},
		{"windows", `\home\me\code\wt`, true},
		{"windows", "C:/Users/me/wt", false},
		{"windows", `E:\code\wt`, false},
		{"windows", "//server/share/wt", false},
		{"windows", `\\server\share\wt`, false},
	} {
		if got := foreignPathOn(tc.goos, tc.path); got != tc.want {
			t.Errorf("foreignPathOn(%s, %q) = %v", tc.goos, tc.path, got)
		}
	}
}

// Dual boot: a worktree the other OS registered in a shared repo is skipped,
// while one of this OS whose folder is gone still counts as missing.
func TestOtherOSWorktreeSkipped(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	main := fixtures.Clean(t, e.root, "app")
	other := "/home/me/wt-other/.git"
	if runtimeGOOS() != "windows" {
		other = "C:/Users/me/wt-other/.git"
	}
	for _, name := range []string{"wt-other", "wt-gone"} {
		dir := filepath.Join(e.root, name)
		fixtures.Git(t, main, "worktree", "add", "-b", name, dir)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	gitdir := filepath.Join(main, ".git", "worktrees", "wt-other", "gitdir")
	if err := os.WriteFile(gitdir, []byte(other+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range e.scan(t).Found {
		got[filepath.Base(f.Path)] = f.Missing
	}
	if missing, ok := got["wt-gone"]; len(got) != 2 || !ok || !missing {
		t.Errorf("found (name: missing) %v, want app and a missing wt-gone", got)
	}
}

// A tracked folder the agent may not read (macOS privacy protection for a
// background job, or plain permissions) is reported as denied: not gone, and
// its checkouts aren't tombstoned as deleted.
func TestDeniedRootKeepsCheckouts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "locked")
	if rep := e.scan(t); len(rep.Found) != 1 {
		t.Fatalf("found %d checkouts", len(rep.Found))
	}
	_ = e.st.Ack(1 << 40)

	if err := os.Chmod(e.root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(e.root, 0o755) })
	rep := e.scan(t)
	if len(rep.Discovery.Denied) != 1 || rep.Discovery.Denied[0] != e.root {
		t.Errorf("denied = %v, want [%s]", rep.Discovery.Denied, e.root)
	}
	if len(rep.Discovery.Gone) != 0 || len(rep.Discovery.Offline) != 0 {
		t.Errorf("denied root counted as gone %v / offline %v", rep.Discovery.Gone, rep.Discovery.Offline)
	}
	if rep.Queued != 0 {
		items, _ := e.st.Pending(10)
		t.Fatalf("queued %d items for an unreadable root: %+v", rep.Queued, items)
	}

	// Access back: the checkout is found again, nothing was lost.
	os.Chmod(e.root, 0o755)
	if rep := e.scan(t); len(rep.Found) != 1 || len(rep.Discovery.Denied) != 0 {
		t.Errorf("after access returned: found %d, denied %v", len(rep.Found), rep.Discovery.Denied)
	}
}

// A denied folder inside a readable root is reported too, and its checkouts stay.
func TestDeniedSubfolderKeepsCheckouts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	e := setup(t, proto.PrivacyMeta)
	docs := filepath.Join(e.root, "Documents")
	fixtures.Clean(t, docs, "inside")
	fixtures.Clean(t, e.root, "outside")
	if rep := e.scan(t); len(rep.Found) != 2 {
		t.Fatalf("found %d checkouts", len(rep.Found))
	}
	_ = e.st.Ack(1 << 40)

	if err := os.Chmod(docs, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(docs, 0o755) })
	rep := e.scan(t)
	if len(rep.Discovery.Denied) != 1 || rep.Discovery.Denied[0] != docs {
		t.Errorf("denied = %v, want [%s]", rep.Discovery.Denied, docs)
	}
	if rep.Queued != 0 {
		items, _ := e.st.Pending(10)
		t.Fatalf("queued %d items: %+v", rep.Queued, items)
	}
}
