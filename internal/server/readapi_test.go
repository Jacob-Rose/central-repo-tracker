package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// api GETs a JSON endpoint with a token into out and returns the status and body.
func (h *harness) api(tok, path string, out any) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.http.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil {
		if resp.StatusCode != 200 {
			h.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
		}
		if err := json.Unmarshal(b, out); err != nil {
			h.t.Fatalf("GET %s: %v\n%s", path, err, b)
		}
	}
	return resp.StatusCode, string(b)
}

type copiesAnswer struct{ Checkouts []apiCheckout }

func (a copiesAnswer) names() string {
	var out []string
	for _, c := range a.Checkouts {
		out = append(out, c.Name)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestAPICheckouts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	tok := h.readToken(1)
	d := h.device("laptop", proto.PrivacyPaths)
	fixtures.Clean(t, d.root, "local") // no remote at all
	ahead, _ := fixtures.WithUpstream(t, d.root, "ahead")
	fixtures.Commit(t, ahead, "a.txt", "one more")
	synced, _ := fixtures.WithUpstream(t, d.root, "synced")
	fixtures.Write(t, filepath.Join(synced, "notes.txt"), "x\n")
	d.sync(t)

	get := func(q string) copiesAnswer {
		var a copiesAnswer
		h.api(tok, "/api/v1/checkouts"+q, &a)
		return a
	}
	h.srv.DB.Exec(`UPDATE checkouts SET agent_tool = 'claude', last_activity = ? WHERE name = 'ahead'`, time.Now().Unix())
	h.srv.DB.Exec(`UPDATE checkouts SET last_activity = 1 WHERE name != 'ahead'`)
	for q, want := range map[string]string{
		"?dirty=1": "synced", "?agent=any": "ahead", "?agent=Claude": "ahead", "?agent=codex": "", "?active=1": "ahead",
		"?repo=ahead": "ahead", "?repo=ahead&dirty=1": "",
	} {
		if got := get(q).names(); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	un := get("?unpushed=1").names()
	if !strings.Contains(un, "ahead") || !strings.Contains(un, "local") || strings.Contains(un, "synced ") || strings.HasSuffix(un, "synced") {
		t.Errorf("unpushed: %q", un)
	}
	if n := len(get("").Checkouts); n != len(get("?dirty=0").Checkouts)+1 {
		t.Errorf("dirty=0 isn't the rest of %d", n)
	}
	// Files only when asked for.
	if c := get("?dirty=1").Checkouts[0]; c.Files != nil || c.Changes.Untracked != 1 || c.Privacy != "paths" || c.ObservedAt == 0 {
		t.Errorf("dirty copy: %+v", c)
	}
	if c := get("?dirty=1&files=1").Checkouts[0]; len(c.Files) != 1 || c.Files[0].Path != "notes.txt" {
		t.Errorf("files: %+v", c.Files)
	}
	// What can't be answered is an error, not an answer to something else.
	for q, code := range map[string]int{"?unpushd=1": 400, "?dirty=yes": 400, "?remote=nope": 400, "?repo=nope": 404, "?device=nope": 404} {
		if got, body := h.api(tok, "/api/v1/checkouts"+q, nil); got != code {
			t.Errorf("%s: %d %s, want %d", q, got, body, code)
		}
	}

	// The project's page has the commits, with their messages.
	var one struct {
		Repo      apiRepo
		Checkouts []apiCheckout
		Branches  []apiBranch
	}
	h.api(tok, "/api/v1/repos/ahead", &one)
	if len(one.Checkouts) != 1 || len(one.Checkouts[0].Unpushed) != 1 || one.Repo.UnpushedCopy != 1 || len(one.Branches) != 1 {
		t.Fatalf("ahead: %+v", one)
	}
	u := one.Checkouts[0].Unpushed[0]
	if u.Reason != "ahead" || *u.Ahead != 1 || len(u.Commits) != 1 || u.Commits[0].Subject != "one more" {
		t.Errorf("unpushed: %+v", u)
	}
}

// A branch counts once, for the copy that has it checked out; and not at all
// once its pull request was squashed.
func TestAPIUnpushedWorktree(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	tok := h.readToken(1)
	d := h.device("laptop", proto.PrivacyMeta)
	main, _ := fixtures.WithUpstream(t, d.root, "app")
	wt := filepath.Join(d.root, "app-wt")
	fixtures.Git(t, main, "remote", "set-head", "origin", "main")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "claude/fix", wt)
	fixtures.Commit(t, wt, "fix.txt", "the fix")
	d.sync(t)
	var a copiesAnswer
	h.api(tok, "/api/v1/checkouts?unpushed=1&repo="+itoa(h.repoOf(t, "app")), &a)
	if a.names() != "app-wt" {
		t.Fatalf("unpushed: %q", a.names())
	}
	u := a.Checkouts[0].Unpushed
	if len(u) != 1 || u[0].Branch != "claude/fix" || u[0].Reason != "never_pushed" || u[0].Ahead == nil || *u[0].Ahead != 1 {
		t.Fatalf("unpushed: %+v", u)
	}
	repo := h.repoOf(t, "app")
	var one struct{ Checkouts []apiCheckout }
	h.api(tok, "/api/v1/repos/"+itoa(repo), &one)
	for _, c := range one.Checkouts {
		for _, u := range c.Unpushed {
			if len(u.Commits) != 1 || u.Commits[0].Subject != "" { // privacy meta
				t.Errorf("commits: %+v", u.Commits)
			}
		}
	}

	acc := h.addForge(t, "github", "https://github.example", "x")
	var fr int64
	if err := h.srv.DB.QueryRow(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch)
		VALUES (?, ?, 'me/app', 'github.example/me/app', '', 'main') RETURNING id`, acc, repo).Scan(&fr); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.DB.Exec(`INSERT INTO forge_merges (forge_repo_id, number, head, head_oid, landed_oid, merged_at)
		VALUES (?, 1, 'claude/fix', ?, 'ff', 1)`, fr, strings.TrimSpace(fixtures.Git(t, wt, "rev-parse", "HEAD"))); err != nil {
		t.Fatal(err)
	}
	h.api(tok, "/api/v1/checkouts?unpushed=1&repo="+itoa(repo), &a)
	if a.names() != "" {
		t.Errorf("unpushed after its pull request landed: %q", a.names())
	}
}

func TestUnpushedBranch(t *testing.T) {
	base := func(n int) *proto.BranchBase { return &proto.BranchBase{Ahead: n} }
	for name, c := range map[string]struct {
		b      proto.Branch
		reason string // "": pushed
	}{
		"in sync":                             {proto.Branch{Upstream: "origin/a"}, ""},
		"ahead":                               {proto.Branch{Upstream: "origin/a", Ahead: 2}, "ahead"},
		"gone":                                {proto.Branch{Upstream: "origin/a", UpstreamGone: true, Base: base(1)}, "upstream_gone"},
		"gone, nothing left":                  {proto.Branch{Upstream: "origin/a", UpstreamGone: true, Base: base(0)}, ""},
		"new, empty":                          {proto.Branch{Base: base(0)}, ""},
		"new":                                 {proto.Branch{Base: base(3)}, "never_pushed"},
		"no remote":                           {proto.Branch{}, "never_pushed"},
		"pushed, no upstream":                 {proto.Branch{OnRemotes: []proto.BranchRemote{{Remote: "nas", Ahead: 4}, {Remote: "origin"}}, Base: base(4)}, ""},
		"no upstream, behind on every remote": {proto.Branch{OnRemotes: []proto.BranchRemote{{Remote: "nas", Ahead: 4}, {Remote: "origin", Ahead: 1}}}, "ahead"},
		"merged":                              {proto.Branch{OID: "aa", Upstream: "origin/a", UpstreamGone: true, Base: base(1)}, ""},
	} {
		u, ok := unpushedBranch(c.b, map[string]bool{"aa": true})
		if ok != (c.reason != "") || ok && u.Reason != c.reason {
			t.Errorf("%s: %v %+v", name, ok, u)
		}
	}
}

func TestAPIReposAttentionActivity(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	tok := h.readToken(1)
	d := h.device("laptop", proto.PrivacyMeta)
	app := fixtures.Clean(t, d.root, "app")
	fixtures.Git(t, app, "remote", "add", "origin", "git@github.com:Me/App.git")
	fixtures.Clean(t, d.root, "other")
	d.sync(t)

	var rs struct{ Repos []apiRepo }
	for q, want := range map[string]int{"": 2, "?q=APP": 1, "?q=zzz": 0,
		"?remote=" + url.QueryEscape("https://github.com/me/app"): 1, "?remote=" + url.QueryEscape("git@github.com:me/nope.git"): 0} {
		h.api(tok, "/api/v1/repos"+q, &rs)
		if len(rs.Repos) != want {
			t.Errorf("repos%s: %+v, want %d", q, rs.Repos, want)
		}
	}
	h.srv.DB.Exec(`UPDATE repos SET archived_at = 1 WHERE slug = 'other'`)
	h.api(tok, "/api/v1/repos", &rs)
	if len(rs.Repos) != 1 || rs.Repos[0].Slug != "app" || rs.Repos[0].Copies != 1 {
		t.Errorf("without archived: %+v", rs.Repos)
	}
	h.api(tok, "/api/v1/repos?archived=1", &rs)
	if len(rs.Repos) != 2 {
		t.Errorf("with archived: %+v", rs.Repos)
	}

	id := h.repoOf(t, "app")
	h.srv.DB.Exec(`DELETE FROM attention_items`)
	for i, x := range []struct {
		sev                 string
		resolved, dismissed any
	}{{"info", nil, 0}, {"alert", nil, 0}, {"warn", nil, 1}, {"warn", 5, 0}} {
		if _, err := h.srv.DB.Exec(`INSERT INTO attention_items (rule, subject, repo_id, severity, title, hint, first_seen, last_seen, resolved_at, dismissed)
			VALUES ('r', ?, ?, ?, 't', 'do this', 1, 1, ?, ?)`, "repo:"+itoa(int64(i)), id, x.sev, x.resolved, x.dismissed); err != nil {
			t.Fatal(err)
		}
	}
	var at struct {
		Attention []apiAttention
		More      bool
	}
	for q, want := range map[string]string{"": "alert info", "?dismissed=1": "alert warn info", "?resolved=1": "alert info warn",
		"?limit=1": "alert", "?repo=other": ""} {
		h.api(tok, "/api/v1/attention"+q, &at)
		var got []string
		for _, a := range at.Attention {
			got = append(got, a.Severity)
		}
		if strings.Join(got, " ") != want || at.More != (q == "?limit=1") {
			t.Errorf("attention%s: %v more=%v, want %s", q, got, at.More, want)
		}
	}

	h.srv.DB.Exec(`DELETE FROM checkout_events`)
	now := time.Now().Unix()
	for _, e := range []struct {
		ago int64
		s   string
	}{{60, "new"}, {3 * 3600, "earlier"}, {3 * 86400, "old"}} {
		h.srv.DB.Exec(`INSERT INTO checkout_events (checkout_id, at, summary) SELECT id, ?, ? FROM checkouts WHERE name = 'app'`, now-e.ago, e.s)
	}
	var ev struct{ Events []apiEvent }
	for q, want := range map[string]string{"": "new earlier", "?since=1h": "new", "?since=7d": "new earlier old", "?since=0&limit=2": "new earlier",
		"?since=" + itoa(now-120): "new", "?repo=other": ""} {
		h.api(tok, "/api/v1/activity"+q, &ev)
		var got []string
		for _, e := range ev.Events {
			got = append(got, e.Summary)
			if e.Repo == nil || e.Repo.Slug != "app" {
				t.Errorf("event without its project: %+v", e)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("activity%s: %v, want %s", q, got, want)
		}
	}
	if code, _ := h.api(tok, "/api/v1/activity?since=yesterday", nil); code != 400 {
		t.Errorf("bad since: %d", code)
	}
}

// Every form of the endpoints keeps members' work apart, archived, removed
// and resolved things included.
func TestAPIMembersSeeOnlyTheirOwn(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	for uid, x := range map[int64][2]string{tm.alice: {"alice", "bob"}, tm.bob: {"bob", "alice"}} {
		tok := tm.readToken(uid)
		for _, p := range []string{"/repos?archived=1", "/repos/shared?deleted=1", "/repos/" + x[0] + "-solo", "/checkouts?deleted=1&files=1",
			"/checkouts?repo=shared&files=1", "/attention?resolved=1&dismissed=1", "/activity?since=0", "/activity?since=0&repo=shared"} {
			code, body := tm.api(tok, "/api/v1"+p, nil)
			if code != 200 || strings.Contains(body, x[1]) {
				t.Errorf("%s GET %s: %d %s", x[0], p, code, body)
			}
			if !strings.Contains(body, x[0]) {
				t.Errorf("%s GET %s lacks their own work: %s", x[0], p, body)
			}
		}
		for _, p := range []string{"/repos/" + x[1] + "-solo", "/checkouts?repo=" + x[1] + "-solo", "/checkouts?device=" + x[1] + "box",
			"/activity?device=" + x[1] + "box", "/attention?repo=" + x[1] + "-solo"} {
			if code, body := tm.api(tok, "/api/v1"+p, nil); code != 404 {
				t.Errorf("%s GET %s: %d %s", x[0], p, code, body)
			}
		}
	}
}
