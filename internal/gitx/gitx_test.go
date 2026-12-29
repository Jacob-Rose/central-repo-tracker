package gitx_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

var ctx = context.Background()

func status(t *testing.T, dir string) *gitx.Status {
	t.Helper()
	s, err := gitx.GetStatus(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func byPath(s *gitx.Status) map[string]gitx.Entry {
	m := map[string]gitx.Entry{}
	for _, e := range s.Entries {
		m[e.Path] = e
	}
	return m
}

func TestClean(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Clean(t, t.TempDir(), "clean")
	s := status(t, dir)
	if s.Branch != "main" || s.OID == "" || s.Detached || s.Unborn || len(s.Entries) != 0 {
		t.Fatalf("unexpected: %+v", s)
	}
	if s.Upstream != "" || s.HasAB {
		t.Fatalf("no upstream expected: %+v", s)
	}
}

// A repo cloned on Linux has core.fileMode=true; on Windows, which has no
// executable bit, that alone must not make files look modified.
func TestSharedRepoFileMode(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Clean(t, t.TempDir(), "shared")
	fixtures.Write(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\n")
	fixtures.Git(t, dir, "add", "run.sh")
	fixtures.Git(t, dir, "update-index", "--chmod=+x", "run.sh")
	fixtures.Git(t, dir, "commit", "-m", "script")
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixtures.Git(t, dir, "config", "core.fileMode", "true")
	if s := status(t, dir); len(s.Entries) != 0 {
		t.Errorf("mode-only difference reported: %+v", s.Entries)
	}
}

func TestUnborn(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Init(t, t.TempDir(), "unborn")
	fixtures.Write(t, filepath.Join(dir, "new.txt"), "x")
	s := status(t, dir)
	if !s.Unborn || s.Branch != "main" || s.OID != "" {
		t.Fatalf("unexpected: %+v", s)
	}
	roots, err := gitx.RootCommits(ctx, dir)
	if err != nil || roots != nil {
		t.Fatalf("roots of unborn = %v, %v", roots, err)
	}
}

func TestMixed(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Mixed(t, t.TempDir(), "mixed")
	s := status(t, dir)
	e := byPath(s)

	want := map[string]string{
		"staged-new.txt":               "A.",
		"README.md":                    ".M",
		"both.txt":                     "MM",
		"renamed.txt":                  "R.",
		"to-delete.txt":                ".D",
		"untracked dir/with space.txt": "??",
		"ünïcødé.txt":                  "??",
		"line\nbreak.txt":              "??",
		".gitignore":                   "??",
	}
	for p, xy := range want {
		got, ok := e[p]
		if !ok {
			t.Errorf("missing %q; have %v", p, keys(e))
			continue
		}
		if got.XY != xy {
			t.Errorf("%q: XY=%s want %s", p, got.XY, xy)
		}
	}
	if _, ok := e["ignored.log"]; ok {
		t.Error("ignored file reported")
	}
	if e["renamed.txt"].OrigPath != "to-rename.txt" {
		t.Errorf("rename orig = %q", e["renamed.txt"].OrigPath)
	}
	if !e["both.txt"].Staged() || !e["both.txt"].Unstaged() {
		t.Error("both.txt should be staged and unstaged")
	}
	if len(s.Entries) != len(want) {
		t.Errorf("got %d entries, want %d: %v", len(s.Entries), len(want), keys(e))
	}
}

func TestConflictAndOps(t *testing.T) {
	fixtures.Isolate(t)
	base := t.TempDir()
	dir := fixtures.Conflict(t, base, "conflict")
	s := status(t, dir)
	if !byPath(s)["README.md"].Conflicted() {
		t.Fatalf("README.md not conflicted: %+v", s.Entries)
	}
	d, err := gitx.ResolveDirs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if op := gitx.Op(d.GitDir); op != "merge" {
		t.Fatalf("op = %q", op)
	}

	rb := fixtures.Rebasing(t, base, "rebasing")
	d, _ = gitx.ResolveDirs(ctx, rb)
	if op := gitx.Op(d.GitDir); op != "rebase" {
		t.Fatalf("op = %q", op)
	}
	if s := status(t, rb); !s.Detached {
		t.Fatalf("mid-rebase HEAD should be detached: %+v", s)
	}
}

func TestDetached(t *testing.T) {
	fixtures.Isolate(t)
	s := status(t, fixtures.Detached(t, t.TempDir(), "detached"))
	if !s.Detached || s.Branch != "" || s.OID == "" {
		t.Fatalf("unexpected: %+v", s)
	}
}

func TestStash(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Stashed(t, t.TempDir(), "stash")
	if s := status(t, dir); s.StashEntries != 2 || len(s.Entries) != 0 {
		t.Fatalf("unexpected: %+v", s)
	}
	ts, err := gitx.StashTimes(ctx, dir)
	if err != nil || len(ts) != 2 {
		t.Fatalf("stash times %v %v", ts, err)
	}
}

func TestUpstreamAheadBehindGone(t *testing.T) {
	fixtures.Isolate(t)
	base := t.TempDir()
	clone, bare := fixtures.WithUpstream(t, base, "up")
	s := status(t, clone)
	if s.Upstream != "origin/main" || !s.HasAB || s.Ahead != 0 || s.Behind != 0 {
		t.Fatalf("in sync expected: %+v", s)
	}

	// Remote gets a commit (via another clone), local gets two.
	other := filepath.Join(base, "other")
	fixtures.Git(t, base, "clone", "-q", bare, other)
	fixtures.Commit(t, other, "README.md", "remote work")
	fixtures.Git(t, other, "push", "-q")
	fixtures.Git(t, clone, "fetch", "-q")
	fixtures.Commit(t, clone, "README.md", "local 1")
	fixtures.Commit(t, clone, "README.md", "local 2")
	s = status(t, clone)
	if s.Ahead != 2 || s.Behind != 1 {
		t.Fatalf("ahead/behind: %+v", s)
	}

	refs, err := gitx.ListRefs(ctx, clone)
	if err != nil {
		t.Fatal(err)
	}
	var main gitx.Ref
	for _, r := range refs {
		if r.Name == "refs/heads/main" {
			main = r
		}
		if r.Name == "refs/remotes/origin/HEAD" {
			t.Error("symbolic origin/HEAD should be skipped")
		}
	}
	if main.Upstream != "refs/remotes/origin/main" || main.Ahead != 2 || main.Behind != 1 {
		t.Fatalf("main ref: %+v", main)
	}

	msgs, err := gitx.CommitMessages(ctx, clone, 10, "@{u}..HEAD")
	if err != nil || len(msgs) != 2 || msgs[0] != "local 2" {
		t.Fatalf("unpushed messages: %q %v", msgs, err)
	}

	// Upstream branch deleted on the remote, then pruned locally.
	fixtures.Git(t, clone, "checkout", "-qb", "doomed")
	fixtures.Git(t, clone, "push", "-qu", "origin", "doomed")
	fixtures.Git(t, other, "push", "-q", "origin", "--delete", "doomed")
	fixtures.Git(t, clone, "fetch", "-q", "--prune")
	s = status(t, clone)
	if s.Upstream != "origin/doomed" || s.HasAB {
		t.Fatalf("gone upstream should have no ab: %+v", s)
	}
	refs, _ = gitx.ListRefs(ctx, clone)
	for _, r := range refs {
		if r.Name == "refs/heads/doomed" && !r.UpstreamGone {
			t.Fatalf("doomed should be gone: %+v", r)
		}
	}
}

func TestWorktrees(t *testing.T) {
	fixtures.Isolate(t)
	main, normal, locked, gone := fixtures.Worktrees(t, t.TempDir(), "wt")
	wts, err := gitx.ListWorktrees(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if len(wts) != 4 {
		t.Fatalf("want 4 worktrees, got %+v", wts)
	}
	byP := map[string]gitx.Worktree{}
	for _, w := range wts {
		byP[w.Path] = w
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }
	if w := byP[real(normal)]; w.Branch != "refs/heads/claude/fix-login" || w.Locked || w.Prunable {
		t.Errorf("normal: %+v (all: %+v)", w, wts)
	}
	if w := byP[real(locked)]; !w.Locked || w.LockReason != "on usb" {
		t.Errorf("locked: %+v", w)
	}
	if w := byP[gone]; !w.Prunable {
		t.Errorf("gone: %+v", w)
	}

	d, err := gitx.ResolveDirs(ctx, normal)
	if err != nil {
		t.Fatal(err)
	}
	if !d.IsLinkedWorktree() || d.WorktreeName() == "" {
		t.Fatalf("dirs: %+v", d)
	}
	md, _ := gitx.ResolveDirs(ctx, main)
	if md.IsLinkedWorktree() || md.CommonDir != d.CommonDir {
		t.Fatalf("main dirs %+v vs %+v", md, d)
	}
	if s := status(t, normal); s.Branch != "claude/fix-login" || len(s.Entries) != 1 {
		t.Fatalf("worktree status: %+v", s)
	}
}

func TestSubmoduleDirty(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Submodule(t, t.TempDir(), "super")
	e := byPath(status(t, dir))["vendor/sub"]
	if !e.Submodule || !e.Unstaged() {
		t.Fatalf("submodule entry: %+v", e)
	}
}

func TestNumstat(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Mixed(t, t.TempDir(), "mixed")
	un, err := gitx.DiffNumstat(ctx, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range un {
		if n.Path == "README.md" && n.Added == 1 && n.Deleted == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("README.md numstat missing: %+v", un)
	}
	os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0, 1, 2, 0}, 0o644)
	fixtures.Git(t, dir, "add", "bin.dat")
	st, _ := gitx.DiffNumstat(ctx, dir, true)
	for _, n := range st {
		if n.Path == "bin.dat" && n.Added != -1 {
			t.Fatalf("binary should be -1: %+v", n)
		}
	}
}

func TestRemotes(t *testing.T) {
	fixtures.Isolate(t)
	dir := fixtures.Clean(t, t.TempDir(), "r")
	fixtures.Git(t, dir, "remote", "add", "origin", "git@github.com:Jake/Foo.git")
	fixtures.Git(t, dir, "remote", "add", "home", "https://git.home.lan/jake/foo")
	rs, err := gitx.ListRemotes(ctx, dir)
	if err != nil || len(rs) != 2 {
		t.Fatalf("%+v %v", rs, err)
	}
	none := fixtures.Clean(t, t.TempDir(), "none")
	if rs, err := gitx.ListRemotes(ctx, none); err != nil || len(rs) != 0 {
		t.Fatalf("no remotes: %+v %v", rs, err)
	}
}

func TestNormalizeRemote(t *testing.T) {
	alias := func(h string) string {
		if h == "gh-personal" {
			return "github.com"
		}
		return ""
	}
	cases := map[string]string{
		"git@github.com:Jake/Foo.git":              "github.com/Jake/Foo",
		"https://github.com/Jake/Foo":              "github.com/Jake/Foo",
		"https://user:tok@GitHub.com/Jake/Foo.git": "github.com/Jake/Foo",
		"ssh://git@git.home.lan:2222/jake/foo.git": "git.home.lan/jake/foo",
		"gh-personal:Jake/Foo.git":                 "github.com/Jake/Foo",
		"/srv/git/foo.git":                         "",
		"file:///srv/git/foo.git":                  "",
		"../foo":                                   "",
		"":                                         "",
	}
	for in, want := range cases {
		if got := gitx.NormalizeRemote(in, alias); got != want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func keys(m map[string]gitx.Entry) []string {
	var k []string
	for p := range m {
		k = append(k, p)
	}
	slices.Sort(k)
	return k
}
