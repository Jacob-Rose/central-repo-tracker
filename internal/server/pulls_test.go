package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// pullForge is a GitHub with one repo, me/proj, and its pull requests.
type pullForge struct {
	ts      *httptest.Server
	mu      sync.Mutex
	pulls   []map[string]any
	reviews string
	status  int // of the pull request list, if not 200
	lists   int
	asked   int // for reviews
}

func newPullForge(t *testing.T) *pullForge {
	f := &pullForge{reviews: `[]`}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch p := strings.TrimPrefix(r.URL.Path, "/api/v3"); {
		case p == "/user/repos":
			json.NewEncoder(w).Encode([]map[string]any{{"full_name": "me/proj", "html_url": "https://github.example/me/proj",
				"default_branch": "main", "open_issues_count": len(f.pulls), "pushed_at": "2026-12-01T00:00:00Z"}})
		case p == "/repos/me/proj/pulls":
			f.lists++
			if f.status != 0 {
				w.WriteHeader(f.status)
				fmt.Fprint(w, `{"message": "Resource not accessible by personal access token"}`)
				return
			}
			json.NewEncoder(w).Encode(f.pulls)
		case strings.HasSuffix(p, "/reviews"):
			f.asked++
			fmt.Fprint(w, f.reviews)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func pullOf(n int, title, author, head string, at int, reviewers ...string) map[string]any {
	rs := []map[string]string{}
	for _, r := range reviewers {
		rs = append(rs, map[string]string{"login": r})
	}
	return map[string]any{"number": n, "title": title, "html_url": fmt.Sprintf("https://github.example/me/proj/pull/%d", n),
		"user": map[string]string{"login": author}, "requested_reviewers": rs,
		"head":       map[string]any{"ref": head, "repo": map[string]string{"full_name": "me/proj"}},
		"base":       map[string]any{"ref": "main"},
		"updated_at": time.Unix(int64(1_790_000_000+at), 0).UTC().Format(time.RFC3339)}
}

func section(page, title string) string {
	i := strings.Index(page, "<h2>"+title+" <span")
	if i < 0 {
		return ""
	}
	return page[i : i+strings.Index(page[i:], "</table>")]
}

func TestPullsPage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := newPullForge(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	co := fixtures.Clean(t, d.root, "proj")
	fixtures.Git(t, co, "remote", "add", "origin", "git@github.example:me/proj.git")
	fixtures.Git(t, co, "switch", "-qc", "feature")
	d.sync(t)
	f.pulls = []map[string]any{pullOf(1, "My feature", "Me", "feature", 1, "someone"),
		pullOf(2, "Look at this", "bot", "bot/fix", 2, "ME"), pullOf(3, "Third party", "other", "x", 3)}

	acc := h.addForge(t, "github", f.ts.URL, "gh-token")
	h.srv.DB.Exec(`UPDATE forge_accounts SET user_id = 1`)
	sync := func() {
		t.Helper()
		h.srv.syncAccountLogged(ctx, acc)
		var e string
		h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts`).Scan(&e)
		if e != "" {
			t.Fatal(e)
		}
	}
	sync()
	web := h.login()
	page := h.get(web, "/pulls")
	for title, want := range map[string]string{"Waiting for your review": "Look at this", "Yours": "My feature", "Other open pull requests": "Third party"} {
		if s := section(page, title); !strings.Contains(s, want) || strings.Count(s, "/pull/") != 1 {
			t.Errorf("%s lacks %q or has more:\n%s", title, want, s)
		}
	}
	var dev string
	h.srv.DB.QueryRow(`SELECT name FROM devices`).Scan(&dev)
	if s := section(page, "Yours"); !strings.Contains(s, dev) || !strings.Contains(s, "waiting for review") {
		t.Errorf("no device with the branch, or no state:\n%s", s)
	}
	if strings.Contains(section(page, "Waiting for your review"), dev) {
		t.Error("a device shown for a branch it isn't on")
	}
	home := h.get(web, "/")
	if !strings.Contains(home, `title="Waiting for your review">1</span>`) {
		t.Error("no count in the menu")
	}
	for _, want := range []string{"My feature", "Look at this", "waiting for your review", "1 more open PR<", `Open PRs <span class="n">1<`} {
		if !strings.Contains(home, want) {
			t.Errorf("the repos list lacks %q", want)
		}
	}
	if strings.Contains(home, "Third party") {
		t.Error("the repos list names someone else's pull request")
	}
	if !strings.Contains(h.get(web, "/?show=pulls"), "My feature") {
		t.Error("the Open PRs filter hides a repo with one")
	}

	// Reviews are read again only for the one that changed, and one that was
	// merged goes away.
	asked := f.asked
	f.reviews = `[{"user": {"login": "someone"}, "state": "APPROVED"}]`
	f.pulls = []map[string]any{pullOf(1, "My feature", "me", "feature", 9), f.pulls[2]}
	sync()
	if f.asked != asked+1 {
		t.Errorf("%d review calls, want 1", f.asked-asked)
	}
	page = h.get(web, "/pulls")
	if !strings.Contains(section(page, "Yours"), ">approved<") || strings.Contains(page, "Look at this") {
		t.Errorf("approval or merge not picked up:\n%s", page)
	}

	// A token without the permission says so and doesn't fail the sync.
	f.status = 403
	sync()
	if page = h.get(web, "/pulls"); !strings.Contains(page, "read pull requests in some repos") {
		t.Error("nothing about the missing permission")
	}
	f.status = 0
	sync()
	if page = h.get(web, "/pulls"); strings.Contains(page, "read pull requests in some repos") || !strings.Contains(page, "My feature") {
		t.Error("the warning stays after the token was fixed")
	}

	// The last one closed: one more list to see that, then none.
	f.pulls = nil
	sync()
	if n := h.count(`SELECT COUNT(*) FROM forge_pulls`); n != 0 {
		t.Fatalf("%d left", n)
	}
	lists := f.lists
	sync()
	if f.lists != lists {
		t.Error("asked for pull requests of a repo without any")
	}
}

// Personal: your own repos, and what involves you. Organization: also what
// the org-wide account lists. Someone else's account: never.
func TestPullsViews(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	alice, bob := h.addUser("alice", RoleMember), h.addUser("bob", RoleMember)
	add := func(owner any, login string, repo int, pulls ...[3]string) {
		t.Helper()
		if _, err := h.srv.DB.Exec(`INSERT INTO repos (id, name, slug, created_at) VALUES (?, ?, ?, 0)`, repo, fmt.Sprint("r", repo), fmt.Sprint("r", repo)); err != nil {
			t.Fatal(err)
		}
		h.srv.DB.Exec(`INSERT INTO forge_accounts (id, kind, base_url, host, username, token_enc, created_at, user_id) VALUES (?, 'github', 'x', 'gh.test', ?, '', 0, ?)`, repo, login, owner)
		h.srv.DB.Exec(`INSERT INTO forge_repos (id, account_id, repo_id, full_name, norm_url, html_url) VALUES (?, ?, ?, ?, 'x', 'x')`, repo, repo, repo, fmt.Sprint("r", repo))
		for i, p := range pulls {
			if _, err := h.srv.DB.Exec(`INSERT INTO forge_pulls (forge_repo_id, number, title, url, author, head, base, reviewers) VALUES (?, ?, ?, ?, ?, 'h', 'b', ?)`,
				repo, i, p[0], p[0], p[1], p[2]); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(alice, "alice-gh", 901, [3]string{"alice-own", "stranger", "[]"})
	add(bob, "bob-gh", 902, [3]string{"bob-own", "bob-gh", "[]"})
	add(nil, "org-bot", 903, [3]string{"org-any", "bob-gh", "[]"}, [3]string{"org-asks-alice", "bob-gh", `["Alice-GH"]`})
	ps := func(uid int64, org bool) string {
		u, err := h.srv.userByID(context.Background(), uid)
		if err != nil {
			t.Fatal(err)
		}
		u.Personal = !org
		rows, err := h.srv.loadPulls(withViewer(context.Background(), u))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			s := r.Title
			if r.ForMe {
				s += "!"
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		who  int64
		org  bool
		want string
	}{
		{alice, false, "alice-own org-asks-alice!"},
		{alice, true, "alice-own org-any org-asks-alice!"},
		{bob, false, "bob-own org-any org-asks-alice"}, // wrote both
		{1, false, ""},
		{1, true, "alice-own bob-own org-any org-asks-alice"}, // admin
	} {
		if got := ps(c.who, c.org); got != c.want {
			t.Errorf("user %d, org %v: %q, want %q", c.who, c.org, got, c.want)
		}
	}
}

// Merged ones are read once, and again after a push.
func TestMergesSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := newPullForge(t)
	p := pullOf(4, "Done", "x", "topic", 1)
	p["head"].(map[string]any)["sha"], p["merge_commit_sha"], p["merged_at"] = "aaa", "bbb", "2026-12-01T00:00:00Z"
	f.pulls = []map[string]any{p}
	acc := h.addForge(t, "github", f.ts.URL, "gh-token")
	h.srv.syncAccountLogged(context.Background(), acc)
	if n := h.count(`SELECT COUNT(*) FROM forge_merges WHERE number = 4 AND head = 'topic' AND head_oid = 'aaa' AND landed_oid = 'bbb'`); n != 1 {
		t.Fatalf("%d merges", n)
	}
	f.pulls = nil
	h.srv.syncAccountLogged(context.Background(), acc) // sees the last open one go
	lists := f.lists
	h.srv.syncAccountLogged(context.Background(), acc)
	if f.lists != lists || h.count(`SELECT COUNT(*) FROM forge_merges`) != 1 {
		t.Error("read again without a push, or forgotten")
	}
	h.srv.DB.Exec(`UPDATE forge_repos SET merges_at = 1`)
	h.srv.syncAccountLogged(context.Background(), acc)
	if f.lists != lists+1 {
		t.Error("not read after a push")
	}
}

func TestPullWebhook(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := newPullForge(t)
	acc := h.addForge(t, "github", f.ts.URL, "gh-token")
	h.srv.syncAccountLogged(context.Background(), acc)
	f.mu.Lock()
	f.pulls = []map[string]any{pullOf(1, "New", "x", "y", 1)}
	f.mu.Unlock()
	r := httptest.NewRequest("POST", "/hooks/github", nil)
	n, err := h.srv.applyHook(r, "pull_request", hookPayload{}, []string{"github.example/me/proj"})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	for range 200 {
		if h.count(`SELECT COUNT(*) FROM forge_pulls`) == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the hook didn't bring the pull request")
}
