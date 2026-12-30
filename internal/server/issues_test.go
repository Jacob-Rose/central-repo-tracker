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
)

// issueForge is a Gitea with one repo, me/proj, and its issues.
type issueForge struct {
	ts     *httptest.Server
	mu     sync.Mutex
	issues []map[string]any
	status int // of the issue list, if not 200
	lists  int
}

func newIssueForge(t *testing.T) *issueForge {
	f := &issueForge{}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch strings.TrimPrefix(r.URL.Path, "/api/v1") {
		case "/user/repos":
			json.NewEncoder(w).Encode([]map[string]any{{"full_name": "me/proj", "html_url": "https://git.example/me/proj",
				"default_branch": "main", "open_issues_count": len(f.issues), "updated_at": "2026-12-01T00:00:00Z"}})
		case "/repos/me/proj/issues":
			f.lists++
			if f.status != 0 {
				w.WriteHeader(f.status)
				fmt.Fprint(w, `{"message": "token does not have at least one of required scope(s): [read:issue]"}`)
				return
			}
			json.NewEncoder(w).Encode(f.issues)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func issueOf(n int, title, author, label string, assignees ...string) map[string]any {
	as := []map[string]string{}
	for _, a := range assignees {
		as = append(as, map[string]string{"login": a})
	}
	return map[string]any{"number": n, "title": title, "html_url": fmt.Sprintf("https://git.example/me/proj/issues/%d", n),
		"user": map[string]string{"login": author}, "assignees": as, "labels": []map[string]string{{"name": label}},
		"updated_at": time.Unix(int64(1_790_000_000+n), 0).UTC().Format(time.RFC3339)}
}

func TestIssuesPage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := newIssueForge(t)
	f.issues = []map[string]any{issueOf(1, "Mine to fix", "other", "bug", "ME"), issueOf(2, "I found this", "Me", "idea"),
		issueOf(3, "Third party", "other", "bug", "someone")}
	acc := h.addForge(t, "gitea", f.ts.URL, "tok")
	h.srv.DB.Exec(`UPDATE forge_accounts SET user_id = 1`)
	sync := func() {
		t.Helper()
		h.srv.syncAccountLogged(context.Background(), acc)
		var e string
		h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts`).Scan(&e)
		if e != "" {
			t.Fatal(e)
		}
	}
	sync()
	web := h.login()
	page := h.get(web, "/issues")
	for title, want := range map[string]string{"Assigned to you": "Mine to fix", "Opened by you": "I found this", "Other open issues": "Third party"} {
		if s := section(page, title); !strings.Contains(s, want) || strings.Count(s, "/me/proj/issues/") != 1 {
			t.Errorf("%s lacks %q or has more:\n%s", title, want, s)
		}
	}
	for q, want := range map[string][3]bool{ // which of the three are left
		"?q=BUG": {true, false, true}, "?q=someone": {false, false, true}, "?repo=proj": {true, true, true},
		"?repo=nope": {}, "?repo=proj&q=found": {false, true, false},
	} {
		page := h.get(web, "/issues"+q)
		for i, title := range []string{"Mine to fix", "I found this", "Third party"} {
			if strings.Contains(page, title) != want[i] {
				t.Errorf("%s: %q shown: %v", q, title, !want[i])
			}
		}
	}
	for _, p := range []string{"/", "/?show=issues", "/repos/proj"} {
		if !strings.Contains(h.get(web, p), `href="/issues?repo=proj">3 open issues, 1 assigned to you</a>`) {
			t.Errorf("no count on %s", p)
		}
	}

	// A token without the permission says so and doesn't fail the sync.
	f.status = 403
	sync()
	if page = h.get(web, "/issues"); !strings.Contains(page, "read issues in some repos") {
		t.Error("nothing about the missing permission")
	}
	f.status = 0
	sync()
	if page = h.get(web, "/issues"); strings.Contains(page, "read issues in some repos") || !strings.Contains(page, "Third party") {
		t.Error("the warning stays after the token was fixed")
	}

	// The last one closed: one more list to see that, then none.
	f.issues = nil
	sync()
	if n := h.count(`SELECT COUNT(*) FROM forge_issues`); n != 0 {
		t.Fatalf("%d left", n)
	}
	lists := f.lists
	sync()
	if f.lists != lists {
		t.Error("asked for issues of a repo without any")
	}
}

// The same people see issues as see pull requests.
func TestIssuesViews(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	alice, bob := h.addUser("alice", RoleMember), h.addUser("bob", RoleMember)
	for i, a := range []struct {
		owner  any
		login  string
		issues [][3]string // title, author, assignees
	}{
		{alice, "alice-gh", [][3]string{{"alice-own", "stranger", "[]"}}},
		{bob, "bob-gh", [][3]string{{"bob-own", "bob-gh", "[]"}}},
		{nil, "org-bot", [][3]string{{"org-any", "bob-gh", "[]"}, {"org-for-alice", "x", `["Alice-GH"]`}}},
	} {
		id := 901 + i
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO repos (id, name, slug, created_at) VALUES (?, ?, ?, 0)`, []any{id, fmt.Sprint("r", id), fmt.Sprint("r", id)}},
			{`INSERT INTO forge_accounts (id, kind, base_url, host, username, token_enc, created_at, user_id) VALUES (?, 'github', 'x', 'gh.test', ?, '', 0, ?)`, []any{id, a.login, a.owner}},
			{`INSERT INTO forge_repos (id, account_id, repo_id, full_name, norm_url, html_url) VALUES (?, ?, ?, ?, 'x', 'x')`, []any{id, id, id, fmt.Sprint("r", id)}},
		} {
			if _, err := h.srv.DB.Exec(q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
		for n, is := range a.issues {
			if _, err := h.srv.DB.Exec(`INSERT INTO forge_issues (forge_repo_id, number, title, url, author, assignees) VALUES (?, ?, ?, ?, ?, ?)`,
				id, n, is[0], is[0], is[1], is[2]); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		who  int64
		org  bool
		want string
	}{
		{alice, false, "alice-own org-for-alice!"},
		{alice, true, "alice-own org-any org-for-alice!"},
		{bob, false, "bob-own org-any"},
		{1, false, ""},
		{1, true, "alice-own bob-own org-any org-for-alice"}, // admin
	} {
		u, err := h.srv.userByID(context.Background(), c.who)
		if err != nil {
			t.Fatal(err)
		}
		u.Personal = !c.org
		rows, err := h.srv.loadIssues(withViewer(context.Background(), u))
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
		if got := strings.Join(out, " "); got != c.want {
			t.Errorf("user %d, org %v: %q, want %q", c.who, c.org, got, c.want)
		}
	}
}

func TestIssueWebhook(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := newIssueForge(t)
	acc := h.addForge(t, "gitea", f.ts.URL, "tok")
	h.srv.syncAccountLogged(context.Background(), acc)
	for i, event := range []string{"issues", "issue_comment"} {
		f.mu.Lock()
		f.issues = append(f.issues, issueOf(i+1, "New", "x", "y"))
		f.mu.Unlock()
		r := httptest.NewRequest("POST", "/hooks/gitea", nil)
		if n, err := h.srv.applyHook(r, event, hookPayload{}, []string{"git.example/me/proj"}); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		for try := 0; h.count(`SELECT COUNT(*) FROM forge_issues`) != i+1; try++ {
			if try == 200 {
				t.Fatalf("%s didn't bring the issue", event)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
