package server

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestSameProjectAcrossHosts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Gitea pull mirror of a GitHub repo: one project without any checkout.
	ff := newFakeForge(t)
	h.srv.syncAccountLogged(ctx, h.addForge(t, "github", ff.ts.URL, "gh-token"))
	h.srv.syncAccountLogged(ctx, h.addForge(t, "gitea", ff.ts.URL, "gt-token"))
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos WHERE full_name = 'me/proj'`); n != 1 {
		t.Fatalf("mirror not merged with its original: %d repos", n)
	}

	// Same history and name, but one device only has the GitHub remote and
	// another only the Gitea remote.
	a := h.device("laptop", proto.PrivacyMeta)
	b := h.device("desktop", proto.PrivacyMeta)
	src := fixtures.Clean(t, t.TempDir(), "app")
	ca := filepath.Join(a.root, "app")
	cb := filepath.Join(b.root, "app")
	fixtures.Git(t, a.root, "clone", "-q", src, ca)
	fixtures.Git(t, b.root, "clone", "-q", src, cb)
	fixtures.Git(t, ca, "remote", "set-url", "origin", "git@github.com:me/app.git")
	fixtures.Git(t, cb, "remote", "set-url", "origin", "https://git.home.lan/me/app")
	a.sync(t)
	b.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name = 'app'`); n != 1 {
		t.Fatalf("root commit + name didn't merge: %d", n)
	}
}

// Splits made by hand in earlier versions still hold, even against a device
// that has both remotes.
func TestEarlierSplitHolds(t *testing.T) {
	h := newHarness(t)
	a := h.device("laptop", proto.PrivacyMeta)
	b := h.device("desktop", proto.PrivacyMeta)
	src := fixtures.Clean(t, t.TempDir(), "app")
	ca := filepath.Join(a.root, "app")
	cb := filepath.Join(b.root, "app")
	fixtures.Git(t, a.root, "clone", "-q", src, ca)
	fixtures.Git(t, b.root, "clone", "-q", src, cb)
	fixtures.Git(t, ca, "remote", "set-url", "origin", "git@github.com:me/app.git")
	fixtures.Git(t, cb, "remote", "set-url", "origin", "https://git.home.lan/me/app")
	a.sync(t)
	b.sync(t)

	// What a split left behind: the Gitea URL and the desktop checkout in a
	// repo of their own, and the pair recorded as separated.
	res, _ := h.srv.DB.Exec(`INSERT INTO repos (name, created_at) VALUES ('app', 0)`)
	split, _ := res.LastInsertId()
	h.srv.DB.Exec(`UPDATE repo_identities SET repo_id = ? WHERE value = 'git.home.lan/me/app'`, split)
	rows, _ := b.st.Checkouts()
	h.srv.DB.Exec(`UPDATE checkouts SET repo_id = ? WHERE key = ?`, split, rows[0].Key)
	h.srv.DB.Exec(`INSERT INTO repo_separations (a, b) VALUES
		('github.com/me/app', 'git.home.lan/me/app'), ('git.home.lan/me/app', 'github.com/me/app')`)

	fixtures.Git(t, ca, "remote", "add", "home", "https://git.home.lan/me/app")
	fixtures.Commit(t, ca, "x.txt", "more")
	a.sync(t)
	b.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name = 'app'`); n != 2 {
		t.Fatalf("automatic matching undid an earlier split: %d", n)
	}
}

func TestSameProjectByHistory(t *testing.T) {
	h := newHarness(t)
	a := h.device("laptop", proto.PrivacyMeta)
	b := h.device("nas", proto.PrivacyMeta)
	repoOf := func(name string) int64 {
		var id int64
		h.srv.DB.QueryRow(`SELECT repo_id FROM checkouts WHERE name = ?`, name).Scan(&id)
		return id
	}

	// One project under two names on two hosts, the NAS copy 20 commits
	// behind and with an unpushed commit of its own.
	src := fixtures.Clean(t, t.TempDir(), "tracker")
	for i := range 30 {
		fixtures.Commit(t, src, "log.txt", fmt.Sprintf("change %d", i))
	}
	ca := filepath.Join(a.root, "central-repo-tracker")
	cb := filepath.Join(b.root, "repo-tracker")
	fixtures.Git(t, a.root, "clone", "-q", src, ca)
	fixtures.Git(t, b.root, "clone", "-q", src, cb)
	fixtures.Git(t, ca, "remote", "set-url", "origin", "git@github.com:me/central-repo-tracker.git")
	fixtures.Git(t, cb, "remote", "set-url", "origin", "https://git.home.lan/me/repo-tracker")
	fixtures.Git(t, cb, "reset", "-q", "--hard", "HEAD~20")
	fixtures.Commit(t, cb, "notes.txt", "local tweak")
	a.sync(t)
	b.sync(t)
	if repoOf("central-repo-tracker") != repoOf("repo-tracker") {
		t.Fatal("renamed, out-of-date copy not recognized as the same project")
	}

	// Two projects started from one starter repo are not one project.
	starter := fixtures.Clean(t, t.TempDir(), "starter")
	for _, name := range []string{"shop", "blog"} {
		dir := filepath.Join(a.root, name)
		fixtures.Git(t, a.root, "clone", "-q", starter, dir)
		fixtures.Git(t, dir, "remote", "set-url", "origin", "git@github.com:me/"+name+".git")
		for i := range 15 {
			fixtures.Commit(t, dir, "app.txt", fmt.Sprintf("%s work %d", name, i))
		}
	}
	a.sync(t)
	if repoOf("shop") == repoOf("blog") {
		t.Fatal("projects sharing only a starter were joined")
	}
}

// GitHub paths are case-insensitive: two spellings of one URL are one repo,
// even for checkouts that share no history.
func TestRemoteURLCase(t *testing.T) {
	h := newHarness(t)
	a := h.device("laptop", proto.PrivacyMeta)
	b := h.device("desktop", proto.PrivacyMeta)
	ca := fixtures.Init(t, a.root, "Tool")
	cb := fixtures.Init(t, b.root, "tool")
	fixtures.Commit(t, ca, "a.txt", "laptop's start")
	fixtures.Commit(t, cb, "b.txt", "desktop's start")
	fixtures.Git(t, ca, "remote", "add", "origin", "git@github.com:Me/Tool.git")
	fixtures.Git(t, cb, "remote", "add", "origin", "https://github.com/me/tool")
	a.sync(t)
	b.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name IN ('Tool', 'tool')`); n != 1 {
		t.Fatalf("one GitHub repo, two spellings: %d repos", n)
	}
}
