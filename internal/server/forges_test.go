package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// fakeForge serves a minimal GitHub (under /api/v3) and Gitea (under /api/v1).
type fakeForge struct {
	ts       *httptest.Server
	branches map[string]string // name → sha
	known    map[string]bool   // commits the forge has
	ahead    map[string]int    // "base...head" → commits in head not in base
	gitea    map[string]string // Gitea's branches: name → sha
	calls    atomic.Int32
}

func newFakeForge(t *testing.T) *fakeForge {
	f := &fakeForge{branches: map[string]string{}, known: map[string]bool{}, ahead: map[string]int{},
		gitea: map[string]string{"main": "abc"}}
	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	auth := func(w http.ResponseWriter, r *http.Request, want string) bool {
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(401)
			return false
		}
		f.calls.Add(1)
		return true
	}
	// GitHub
	mux.HandleFunc("/api/v3/user", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r, "Bearer gh-token") {
			j(w, map[string]string{"login": "me"})
		}
	})
	mux.HandleFunc("/api/v3/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		if r.URL.Query().Get("page") == "2" {
			// Org repos the user can see but never touched.
			j(w, []map[string]any{{"full_name": "me/forge-only", "html_url": "https://github.example/me/forge-only",
				"default_branch": "main", "pushed_at": "2026-01-01T00:00:00Z", "archived": true},
				{"full_name": "EpicGames/UGCExample", "html_url": "https://github.example/EpicGames/UGCExample", "default_branch": "main"},
				{"full_name": "EpicGames/Shave-And-A-Haircut", "html_url": "https://github.example/EpicGames/Shave-And-A-Haircut", "default_branch": "main"}})
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/v3/user/repos?page=2>; rel="next"`, f.ts.URL))
		repos := []map[string]any{{"full_name": "me/proj", "html_url": "https://github.example/me/proj",
			"ssh_url": "git@github.example:me/proj.git", "default_branch": "main",
			"pushed_at": time.Now().UTC().Format(time.RFC3339), "private": true}}
		// Another person's repos are listed only when asked for.
		if slices.Contains(strings.Split(r.URL.Query().Get("affiliation"), ","), "collaborator") {
			for _, n := range []string{"shared", "elsewhere"} {
				repos = append(repos, map[string]any{"full_name": "Friend/" + n, "html_url": "https://github.example/Friend/" + n,
					"default_branch": "main", "pushed_at": "2026-12-01T00:00:00Z", "private": true})
			}
		}
		j(w, repos)
	})
	mux.HandleFunc("/api/v3/repos/me/proj/branches", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		var out []map[string]any
		for n, sha := range f.branches {
			out = append(out, map[string]any{"name": n, "commit": map[string]string{"sha": sha}})
		}
		j(w, out)
	})
	mux.HandleFunc("/api/v3/repos/Friend/shared/branches", func(w http.ResponseWriter, r *http.Request) {
		j(w, []map[string]any{{"name": "main", "commit": map[string]string{"sha": f.branches["main"]}}})
	})
	mux.HandleFunc("/api/v3/repos/me/forge-only/branches", func(w http.ResponseWriter, r *http.Request) { j(w, []any{}) })
	mux.HandleFunc("/api/v3/repos/me/proj/compare/", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		spec := strings.TrimPrefix(r.URL.Path, "/api/v3/repos/me/proj/compare/")
		base, head, _ := strings.Cut(spec, "...")
		if !f.known[base] || !f.known[head] {
			w.WriteHeader(404)
			return
		}
		j(w, map[string]int{"ahead_by": f.ahead[base+"..."+head], "behind_by": f.ahead[head+"..."+base]})
	})
	// Gitea
	mux.HandleFunc("/api/v1/user", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r, "token gt-token") {
			j(w, map[string]string{"login": "me"})
		}
	})
	mux.HandleFunc("/api/v1/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "token gt-token") {
			return
		}
		// Gitea without SSH_DOMAIN reports ssh URLs on localhost.
		j(w, []map[string]any{{"full_name": "me/proj", "html_url": "https://git.home.lan/me/proj",
			"clone_url": "http://192.168.1.5:3000/me/proj.git", "ssh_url": "git@localhost:me/proj.git",
			"default_branch": "main", "updated_at": "2026-12-01T00:00:00Z", "mirror": true, "mirror_interval": "2h0m0s",
			"original_url": "https://github.example/me/proj.git"}})
	})
	mux.HandleFunc("/api/v1/user/orgs", func(w http.ResponseWriter, r *http.Request) { j(w, []any{}) })
	mux.HandleFunc("/api/v1/repos/me/proj/branches", func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]any
		for n, sha := range f.gitea {
			out = append(out, map[string]any{"name": n, "commit": map[string]string{"id": sha}})
		}
		j(w, out)
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func (h *harness) addForge(t *testing.T, kind, base, token string) int64 {
	t.Helper()
	enc, err := h.srv.seal(token)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.srv.DB.Exec(`INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at) VALUES (?, ?, ?, 'me', ?, ?)`,
		kind, base, "test", enc, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestForgeSyncAndCompare(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	d := h.device("laptop", proto.PrivacyMeta)
	ctx := context.Background()

	// Local clone of "me/proj" with 2 unpushed commits; meanwhile the forge
	// got 1 commit the laptop hasn't fetched.
	clone, bare := fixtures.WithUpstream(t, d.root, "proj")
	up := fixtures.Git(t, clone, "rev-parse", "origin/main")
	other := filepath.Join(t.TempDir(), "other")
	fixtures.Git(t, d.root, "clone", "-q", bare, other)
	fixtures.Commit(t, other, "README.md", "forge work")
	fixtures.Git(t, other, "push", "-q")
	forgeHead := fixtures.Git(t, other, "rev-parse", "HEAD")
	fixtures.Commit(t, clone, "README.md", "local 1")
	fixtures.Commit(t, clone, "README.md", "local 2")
	fixtures.Git(t, clone, "remote", "set-url", "origin", "git@github.example:me/proj.git")
	d.sync(t)

	ff.branches["main"] = forgeHead
	ff.known[up], ff.known[forgeHead] = true, true
	ff.ahead[up+"..."+forgeHead] = 1

	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	h.srv.syncAccountLogged(ctx, gh)
	var lastErr string
	h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts WHERE id = ?`, gh).Scan(&lastErr)
	if lastErr != "" {
		t.Fatalf("sync error: %s", lastErr)
	}
	if n := h.count(`SELECT COUNT(*) FROM forge_repos`); n != 2 {
		t.Fatalf("forge repos %d (pagination?)", n)
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos fr WHERE full_name = 'me/proj'
		AND repo_id = (SELECT repo_id FROM checkouts WHERE name = 'proj')`); n != 1 {
		t.Fatal("forge repo not linked to the local checkout's repo")
	}

	cos, err := h.srv.loadCheckouts(ctx, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var fc *ForgeCompare
	for _, c := range cos {
		if c.Name == "proj" && len(c.Forge) == 1 {
			fc = c.Forge[0]
		}
	}
	if fc == nil || !fc.Known || fc.InSync || fc.LocalAhead != 2 || fc.LocalBehind != 1 {
		t.Fatalf("compare: %+v", fc)
	}

	// Steady state: a second sync with no new pushes lists repos only.
	before := ff.calls.Load()
	h.srv.DB.Exec(`UPDATE forge_repos SET pushed_at = branches_at`) // nothing pushed since
	h.srv.syncAccountLogged(ctx, gh)
	if got := ff.calls.Load() - before; got > 3 {
		t.Errorf("steady-state sync made %d API calls", got)
	}

	// Gitea mirror of the same project: merges once a checkout has both remotes.
	gt := h.addForge(t, "gitea", ff.ts.URL, "gt-token")
	h.srv.syncAccountLogged(ctx, gt)
	fixtures.Git(t, clone, "remote", "add", "home", "https://git.home.lan/me/proj")
	d.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos WHERE full_name = 'me/proj'`); n != 1 {
		t.Fatalf("GitHub and Gitea copies not merged: %d repos", n)
	}

	web := h.login()
	page := h.get(web, "/")
	for _, want := range []string{"forge-only", "me/proj"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	h.get(web, "/forges")

	// Wrong secret key → clear error, no crash.
	h.srv.SecretKey = []byte("other")
	h.srv.syncAccountLogged(ctx, gh)
	h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts WHERE id = ?`, gh).Scan(&lastErr)
	if !strings.Contains(lastErr, "decrypt") {
		t.Errorf("expected decrypt error, got %q", lastErr)
	}
}

// One Gitea reached by several names: its own URLs, a LAN address in its clone
// URLs, and an ssh name the user confirms from a suggestion.
func TestForgeHostAliases(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "proj")
	head := fixtures.Git(t, clone, "rev-parse", "HEAD")
	ff.gitea["main"] = head

	gt := h.addForge(t, "gitea", ff.ts.URL, "gt-token")
	h.srv.syncAccountLogged(ctx, gt)
	if n := h.count(`SELECT COUNT(*) FROM forge_host_aliases WHERE account_id = ? AND host IN ('git.home.lan', '192.168.1.5')`, gt); n != 2 {
		t.Errorf("api aliases: %d", n)
	}
	if n := h.count(`SELECT COUNT(*) FROM forge_host_aliases WHERE host = 'localhost'`) +
		h.count(`SELECT COUNT(*) FROM repo_identities WHERE value LIKE 'localhost/%'`); n != 0 {
		t.Error("Gitea's localhost ssh URL was taken as a name for it")
	}

	// The LAN address, path in another case: still the forge's repo.
	fixtures.Git(t, clone, "remote", "set-url", "origin", "http://192.168.1.5:3000/Me/Proj.git")
	// An ssh name nobody told the server about, with the same commits.
	fixtures.Git(t, clone, "remote", "add", "nas", "ssh://git@jake-nas/me/proj.git")
	fixtures.Git(t, clone, "update-ref", "refs/remotes/nas/main", "HEAD")
	d.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM (SELECT repo_id FROM forge_repos UNION ALL
		SELECT repo_id FROM checkouts WHERE name = 'proj')`); n != 1 {
		t.Fatalf("checkout not joined with the forge repo: %d repos", n)
	}

	web := h.login()
	page := h.get(web, "/forges")
	if !strings.Contains(page, "Is jake-nas the same server as test?") {
		t.Fatalf("no alias suggestion on /forges")
	}
	resp, err := web.PostForm(h.http.URL+fmt.Sprintf("/forges/%d/aliases", gt), url.Values{"host": {"jake-nas"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if strings.Contains(h.get(web, "/forges"), "Is jake-nas") {
		t.Error("suggestion still shown after accepting it")
	}

	cos, err := h.srv.loadCheckouts(ctx, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var c *Checkout
	for _, x := range cos {
		if x.Name == "proj" {
			c = x
		}
	}
	if c.remoteKey["nas"] != "git.home.lan/me/proj" || c.remoteKey["origin"] != "git.home.lan/me/proj" {
		t.Errorf("remote keys: %v", c.remoteKey)
	}
	if len(c.Forge) != 1 || !c.Forge[0].InSync {
		t.Errorf("forge compares: %+v", c.Forge)
	}
	sums := buildRemoteSummaries(cos)
	if len(sums) != 1 || sums[0].Names != "nas, origin" || len(sums[0].InSync) != 1 {
		t.Errorf("one repository under two names should be one remote: %+v", sums)
	}
}

// A checkout is compared with every forge that hosts one of its remotes, not
// only the one it tracks.
func TestCompareWithEveryForge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "proj")
	head := fixtures.Git(t, clone, "rev-parse", "HEAD")
	fixtures.Git(t, clone, "remote", "set-url", "origin", "git@github.example:me/proj.git")
	fixtures.Git(t, clone, "remote", "add", "home", "https://git.home.lan/me/proj")
	fixtures.Git(t, clone, "update-ref", "refs/remotes/home/main", "HEAD")
	d.sync(t)
	ff.branches["main"] = head
	ff.gitea["main"] = head
	h.srv.syncAccountLogged(ctx, h.addForge(t, "github", ff.ts.URL, "gh-token"))
	h.srv.syncAccountLogged(ctx, h.addForge(t, "gitea", ff.ts.URL, "gt-token"))
	cos, _ := h.srv.loadCheckouts(ctx, 0, false)
	for _, c := range cos {
		if c.Name != "proj" {
			continue
		}
		if len(c.Forge) != 2 || c.Forge[0].Remote != "origin" || c.Forge[1].Remote != "home" || !c.Forge[1].InSync {
			for _, f := range c.Forge {
				t.Logf("%+v", f)
			}
			t.Fatalf("want origin then home, both compared")
		}
	}
}

// Another person's repo the user collaborates on is linked to its checkout.
// One that isn't checked out stays out until the user opts its owner in.
func TestForgeCollaboratorRepo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "shared")
	ff.branches["main"] = fixtures.Git(t, clone, "rev-parse", "HEAD")
	fixtures.Git(t, clone, "remote", "set-url", "origin", "git@github.example:Friend/shared.git")
	d.sync(t)

	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	h.srv.syncAccountLogged(ctx, gh)
	var lastErr string
	h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts WHERE id = ?`, gh).Scan(&lastErr)
	if lastErr != "" {
		t.Fatalf("sync error: %s", lastErr)
	}
	if n := h.count(`SELECT COUNT(*) FROM forge_repos WHERE full_name = 'Friend/shared'
		AND repo_id = (SELECT repo_id FROM checkouts WHERE name = 'shared')`); n != 1 {
		t.Error("collaborator repo not linked to its checkout")
	}
	if n := h.count(`SELECT COUNT(*) FROM forge_repos WHERE full_name = 'Friend/elsewhere'`); n != 0 {
		t.Error("collaborator repo nobody checked out is tracked without opting in")
	}
	if n := h.count(`SELECT repos FROM forge_account_owners WHERE owner = 'friend'`); n != 2 {
		t.Errorf("owner to opt in lists %d repos, want 2", n)
	}
}

// Repos of orgs the user only belongs to stay out unless a device has them
// checked out or the user opts the org in.
func TestForgeOtherOwners(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	ctx := context.Background()
	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	tracked := func() []string {
		var out []string
		rows, _ := h.srv.DB.Query(`SELECT full_name FROM forge_repos ORDER BY full_name`)
		defer rows.Close()
		for rows.Next() {
			var n string
			rows.Scan(&n)
			out = append(out, n)
		}
		return out
	}
	h.srv.syncAccountLogged(ctx, gh)
	if got := strings.Join(tracked(), ","); got != "me/forge-only,me/proj" {
		t.Fatalf("tracked %s", got)
	}
	if n := h.count(`SELECT repos FROM forge_account_owners WHERE owner = 'epicgames' AND include = 0`); n != 2 {
		t.Errorf("epicgames listed with %d repos", n)
	}
	web := h.login()
	if !strings.Contains(h.get(web, "/forges"), "epicgames") {
		t.Error("forges page doesn't offer the org")
	}

	// A device clones one of them (spelled in lowercase): that one is tracked.
	d := h.device("laptop", proto.PrivacyMeta)
	clone := fixtures.Clean(t, d.root, "ugcexample")
	fixtures.Git(t, clone, "remote", "add", "origin", "git@github.example:epicgames/ugcexample.git")
	d.sync(t)
	h.srv.syncAccountLogged(ctx, gh)
	if got := strings.Join(tracked(), ","); got != "EpicGames/UGCExample,me/forge-only,me/proj" {
		t.Fatalf("after checkout: %s", got)
	}

	// Opting the org in tracks all of it; opting out drops what isn't checked out.
	post := func(form url.Values) {
		resp, err := web.PostForm(h.http.URL+fmt.Sprintf("/forges/%d/owners", gh), form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		h.srv.syncAccountLogged(ctx, gh)
	}
	post(url.Values{"owner": {"epicgames"}})
	if n := len(tracked()); n != 4 {
		t.Fatalf("opted in: %v", tracked())
	}
	post(url.Values{})
	if got := strings.Join(tracked(), ","); got != "EpicGames/UGCExample,me/forge-only,me/proj" {
		t.Fatalf("opted out: %s", got)
	}
	if n := h.count(`SELECT COUNT(*) FROM repos WHERE name = 'Shave-And-A-Haircut'`); n != 0 {
		t.Error("dropped org repo left an empty repo behind")
	}
}
