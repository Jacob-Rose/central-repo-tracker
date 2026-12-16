package server

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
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

// GitHub and Gitea copies of one project with no device linking them (as on
// the live server: afterglow, bytejake-store, tapos…) are joined by name plus
// a shared commit; the same name alone never joins.
func TestJoinForgeCopies(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	db := h.srv.DB
	acct := func(kind, host string) int64 {
		res, err := db.Exec(`INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at) VALUES (?, ?, ?, 'me', x'', 0)`,
			kind, "https://"+host, host)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	gh, gt := acct("github", "github.com"), acct("gitea", "nas")
	repo := func(acc int64, full string, branches map[string]string) int64 {
		name := full[strings.LastIndex(full, "/")+1:]
		res, _ := db.Exec(`INSERT INTO repos (name, created_at) VALUES (?, 0)`, name)
		rid, _ := res.LastInsertId()
		res, err := db.Exec(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch, branches_at)
			VALUES (?, ?, ?, ?, '', 'main', 1)`, acc, rid, full, "h"+itoa(acc)+"/"+full)
		if err != nil {
			t.Fatal(err)
		}
		fid, _ := res.LastInsertId()
		for n, o := range branches {
			db.Exec(`INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, ?, ?)`, fid, n, o)
		}
		return fid
	}
	repo(gh, "Me/afterglow", map[string]string{"main": "c11", "mythos": "c31"})
	repo(gt, "me/afterglow", map[string]string{"main": "c11", "mythos": "c14"}) // same main tip
	tGH := repo(gh, "Me/tapos", map[string]string{"main": "t9"})
	repo(gt, "me/tapos", map[string]string{"main": "t4"}) // 5 behind: GitHub has t4
	repo(gh, "Me/notes", map[string]string{"main": "n1"})
	repo(gt, "me/notes", map[string]string{"main": "x1"}) // same name, unrelated
	repo(gh, "Me/eclipse", map[string]string{"main": "e1"})
	repo(gt, "me/eclipse", nil) // empty: proves nothing
	repo(gh, "Me/other", map[string]string{"main": "c11"})
	db.Exec(`INSERT INTO compare_cache (forge_repo_id, base, head, ahead, behind, found, fetched_at) VALUES (?, 't4', 't9', 5, 0, 1, 0)`, tGH)

	h.srv.joinForgeCopies(ctx, nil)
	repos := func(name string) int {
		return h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos WHERE lower(full_name) = lower(?)`, name)
	}
	for name, want := range map[string]int{"me/afterglow": 1, "me/tapos": 1, "me/notes": 2, "me/eclipse": 2} {
		if got := repos(name); got != want {
			t.Errorf("%s: %d repos, want %d", name, got, want)
		}
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos WHERE full_name IN ('Me/other', 'Me/afterglow')`); n != 2 {
		t.Error("a different name joined on a shared commit")
	}
	if n := h.count(`SELECT COUNT(*) FROM repo_merges WHERE reason = 'forge_commits'`); n != 2 {
		t.Errorf("%d merges recorded", n)
	}
}
