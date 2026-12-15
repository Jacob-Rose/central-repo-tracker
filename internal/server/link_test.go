package server

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestSameProjectAcrossHosts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	repos := func() int { return h.count(`SELECT COUNT(*) FROM repos`) }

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
	var appID int64
	h.srv.DB.QueryRow(`SELECT repo_id FROM checkouts WHERE name = 'app' LIMIT 1`).Scan(&appID)

	// Split the Gitea URL off: the desktop checkout moves with it, and a
	// later sync (or a device with both remotes) doesn't undo the split.
	web := h.login()
	before := repos()
	post := func(path string, form url.Values) *http.Response {
		req, _ := http.NewRequest("POST", h.http.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", h.http.URL)
		resp, err := web.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	post("/repos/"+itoa(appID)+"/split", url.Values{"url": {"git.home.lan/me/app"}})
	if repos() != before+1 {
		t.Fatalf("split didn't create a repo")
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name = 'app'`); n != 2 {
		t.Fatalf("after split: %d repos for app", n)
	}
	fixtures.Git(t, ca, "remote", "add", "home", "https://git.home.lan/me/app")
	a.sync(t)
	b.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name = 'app'`); n != 2 {
		t.Fatalf("automatic matching undid the split: %d", n)
	}

	// Linking by hand joins them again, for good.
	var giteaID int64
	h.srv.DB.QueryRow(`SELECT repo_id FROM repo_identities WHERE value = 'git.home.lan/me/app'`).Scan(&giteaID)
	post("/repos/"+itoa(appID)+"/link", url.Values{"other": {itoa(giteaID)}})
	a.sync(t)
	b.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name = 'app'`); n != 1 {
		t.Fatalf("link didn't stick: %d", n)
	}
	page := h.get(web, "/repos/"+itoa(appID))
	if !strings.Contains(page, "git.home.lan/me/app") || !strings.Contains(page, "Split off") {
		t.Error("repo page lacks identities / split controls")
	}
}
