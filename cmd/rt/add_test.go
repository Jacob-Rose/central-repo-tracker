package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// answer makes confirm() read s from a "terminal".
func answer(t *testing.T, s string) {
	t.Helper()
	oldIn, oldTerm := stdin, stdinIsTerm
	stdin = strings.NewReader(s)
	stdinIsTerm = func() bool { return true }
	t.Cleanup(func() { stdin, stdinIsTerm = oldIn, oldTerm })
}

func mkRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*agent.Store, string) {
	t.Helper()
	st, err := agent.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st, dir
}

func rootPaths(t *testing.T, st *agent.Store) []string {
	t.Helper()
	rs, err := st.Roots()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rs {
		out = append(out, r.Path)
	}
	return out
}

func TestAddRefusesFolderWithoutRepos(t *testing.T) {
	st, dir := setup(t)
	os.MkdirAll(filepath.Join(dir, "notes"), 0o755)
	answer(t, "y\n")
	err := cmdAdd(context.Background(), st, []string{dir}, false)
	if err == nil || !strings.Contains(err.Error(), "no git repositories") {
		t.Fatalf("err = %v", err)
	}
	if got := rootPaths(t, st); len(got) != 0 {
		t.Fatalf("roots = %v", got)
	}
}

func TestAddCurrentFolderAsks(t *testing.T) {
	st, dir := setup(t)
	mkRepo(t, filepath.Join(dir, "a"))
	mkRepo(t, filepath.Join(dir, "b"))
	t.Chdir(dir)

	answer(t, "n\n")
	if err := cmdAdd(context.Background(), st, nil, false); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 0 {
		t.Fatalf("declined, but roots = %v", got)
	}

	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, nil, false); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 1 || got[0] != dir {
		t.Fatalf("roots = %v, want [%s]", got, dir)
	}

	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{"."}, false); err == nil || !strings.Contains(err.Error(), "already a root") {
		t.Fatalf("second add: %v", err)
	}
}

func TestAddShellExpandedStarMeansCurrentFolder(t *testing.T) {
	st, dir := setup(t)
	mkRepo(t, filepath.Join(dir, "a"))
	os.MkdirAll(filepath.Join(dir, "b"), 0o755)
	t.Chdir(dir)
	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{"a", "b"}, false); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 1 || got[0] != dir {
		t.Fatalf("roots = %v, want [%s]", got, dir)
	}
	if _, err := resolveAddTarget([]string{"a", "/elsewhere"}); err == nil {
		t.Fatal("unrelated paths should be refused")
	}
}

func TestAddNeedsTerminalOrYes(t *testing.T) {
	st, dir := setup(t)
	mkRepo(t, dir)
	old := stdinIsTerm
	stdinIsTerm = func() bool { return false }
	defer func() { stdinIsTerm = old }()
	if err := cmdAdd(context.Background(), st, []string{dir}, true); err == nil {
		t.Fatal("expected an error without a terminal")
	}
	if err := cmdAdd(context.Background(), st, []string{dir, "-y"}, true); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 1 {
		t.Fatalf("roots = %v", got)
	}
}

func TestAddFoldsNestedRoots(t *testing.T) {
	st, dir := setup(t)
	inner := filepath.Join(dir, "work")
	mkRepo(t, filepath.Join(inner, "x"))
	mkRepo(t, filepath.Join(dir, "y"))
	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{inner, "--privacy", "stats"}, true); err != nil {
		t.Fatal(err)
	}
	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{filepath.Join(inner, "x")}, false); err == nil || !strings.Contains(err.Error(), "inside the root") {
		t.Fatalf("add inside a root: %v", err)
	}
	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{dir}, false); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 1 || got[0] != dir {
		t.Fatalf("roots = %v, want [%s]", got, dir)
	}
	ov, _ := st.Overrides()
	if ov[inner] != proto.PrivacyStats {
		t.Fatalf("overrides = %v, want %s kept at stats", ov, inner)
	}
}

func TestAddDropsRootsWhoseFolderIsGone(t *testing.T) {
	fixtures.Isolate(t)
	st, dir := setup(t)
	old := filepath.Join(dir, "code")
	fixtures.Clean(t, old, "x")
	if err := cmdAdd(context.Background(), st, []string{old, "-y"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := scanNow(context.Background(), st, true); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}

	nw := filepath.Join(dir, "dev")
	fixtures.Clean(t, nw, "y")
	answer(t, "y\n")
	if err := cmdAdd(context.Background(), st, []string{nw}, false); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, st); len(got) != 1 || got[0] != nw {
		t.Fatalf("roots = %v, want only %s", got, nw)
	}
	// The next scan withdraws what was in the deleted folder.
	rep, err := scanNow(context.Background(), st, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("results %d", len(rep.Results))
	}
	rows, _ := st.Checkouts()
	for _, r := range rows {
		if r.Path == filepath.Join(old, "x") {
			t.Fatalf("deleted checkout still tracked: %+v", r)
		}
	}
}

// stray add picks up submodules the user owns and says so.
func TestAddDescribesOwnedSubmodules(t *testing.T) {
	st, dir := setup(t)
	fixtures.Isolate(t)
	super := fixtures.Submodule(t, dir, "app")
	fixtures.Git(t, super, "remote", "add", "origin", "git@github.com:me/app.git")
	fixtures.Git(t, filepath.Join(super, "vendor", "sub"), "remote", "set-url", "origin", "https://github.com/me/lib")
	if _, err := st.SetOwners([]string{"github.com/me"}); err != nil {
		t.Fatal(err)
	}
	repos := agent.Discover(context.Background(), []agent.Root{{Path: super, Privacy: proto.PrivacyMeta}}, st.Owners()).Checkouts
	if got, want := describeRepos(super, repos), "a git repository, plus your submodule vendor/sub"; got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
	if err := cmdAdd(context.Background(), st, []string{super, "-y"}, false); err != nil {
		t.Fatal(err)
	}
}
