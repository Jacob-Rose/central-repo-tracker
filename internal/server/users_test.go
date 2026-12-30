package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

const memberPW = "correct horse battery staple"

func (h *harness) addUser(name, role string) int64 {
	h.t.Helper()
	var id int64
	if err := h.srv.DB.QueryRow(`INSERT INTO users (username, role, password_hash, created_at) VALUES (?, ?, ?, 0) RETURNING id`,
		name, role, hashPassword(memberPW)).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) loginAs(name, pw string) *http.Client {
	h.t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if code, body := h.post(c, "/login", url.Values{"username": {name}, "password": {pw}}); code != http.StatusSeeOther {
		h.t.Fatalf("login as %s: %d\n%s", name, code, body)
	}
	return c
}

func (h *harness) post(c *http.Client, path string, v url.Values) (int, string) {
	h.t.Helper()
	resp, err := c.PostForm(h.http.URL+path, v)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (h *harness) status(c *http.Client, path string) (int, string) {
	h.t.Helper()
	resp, err := c.Get(h.http.URL + path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (h *harness) readToken(uid int64) string {
	h.t.Helper()
	tok := readTokenPrefix + randomToken(32)
	if _, err := h.srv.DB.Exec(`INSERT INTO api_tokens (name, token_hash, scope, created_at, user_id) VALUES ('t', ?, 'read', 0, ?)`,
		hashToken(tok), uid); err != nil {
		h.t.Fatal(err)
	}
	return tok
}

// team is a server with two members. Each has a project of their own and a
// copy of an organization one; alice also has a copy on a device marked
// private. Everyone has "Show people in org" ticked.
type team struct {
	*harness
	alice, bob int64
}

func newTeam(t *testing.T) *team {
	h := newHarness(t)
	tm := &team{harness: h, alice: h.addUser("alice", RoleMember), bob: h.addUser("bob", RoleMember)}
	for _, x := range []struct {
		uid int64
		n   string
	}{{tm.alice, "alice"}, {tm.bob, "bob"}} {
		d := h.deviceFor(x.uid, x.n+"box", proto.PrivacyStats)
		own := fixtures.Clean(t, d.root, x.n+"-solo")
		fixtures.Git(t, own, "remote", "add", "origin", "git@github.com:"+x.n+"/"+x.n+"-solo.git")
		fixtures.Git(t, own, "switch", "-qc", x.n+"-solo-branch")
		fixtures.Write(t, filepath.Join(own, x.n+"-solo-file.txt"), "x\n")
		sh := fixtures.Clean(t, d.root, "shared")
		fixtures.Git(t, sh, "remote", "add", "origin", "git@github.com:org/shared.git")
		fixtures.Git(t, sh, "switch", "-qc", x.n+"-feature")
		fixtures.Git(t, sh, "commit", "-q", "--allow-empty", "-m", x.n+"-secret-subject")
		fixtures.Write(t, filepath.Join(sh, x.n+"-shared-file.txt"), "x\n")
		d.sync(t)
	}
	d := h.deviceFor(tm.alice, "alicesecretbox", proto.PrivacyMeta)
	sh := fixtures.Clean(t, d.root, "shared")
	fixtures.Git(t, sh, "remote", "add", "origin", "git@github.com:org/shared.git")
	fixtures.Git(t, sh, "switch", "-qc", "alice-hush-branch")
	d.sync(t)
	h.srv.DB.Exec(`UPDATE devices SET private = 1 WHERE id = (SELECT device_id FROM checkouts WHERE branch = 'alice-hush-branch')`)
	// Names from the hostname are all alike; make them telling.
	for uid, n := range map[int64]string{tm.alice: "alicebox", tm.bob: "bobbox"} {
		h.srv.DB.Exec(`UPDATE devices SET name = ? WHERE user_id = ? AND private = 0`, n, uid)
	}
	h.srv.DB.Exec(`UPDATE devices SET name = 'alicesecretbox' WHERE private = 1`)
	h.srv.DB.Exec(`UPDATE checkouts SET dirty_since = 1, last_activity = 1`)
	h.srv.DB.Exec(`UPDATE repos SET org = 1 WHERE slug = 'shared'`)
	h.srv.DB.Exec(`UPDATE users SET org_view = 1`) // the most anyone sees
	for uid, n := range map[int64]string{tm.alice: "alice", tm.bob: "bob"} {
		enc, _ := h.srv.seal("forge-token")
		var acc, fr int64
		if err := h.srv.DB.QueryRow(`INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at, user_id)
			VALUES ('gitea', ?, ?, ?, ?, 0, ?) RETURNING id`, "https://"+n+"forge.lan", n+"forge.lan", n+"-login", enc, uid).Scan(&acc); err != nil {
			t.Fatal(err)
		}
		h.srv.DB.Exec(`INSERT INTO forge_host_aliases (account_id, host, source) VALUES (?, ?, 'user')`, acc, n+"alias.lan")
		h.srv.DB.QueryRow(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch)
			VALUES (?, ?, ?, ?, ?, 'main') RETURNING id`, acc, h.repoOf(t, "shared"), n+"/mirror", n+"forge.lan/"+n+"/mirror",
			"https://"+n+"forge.lan/"+n+"/mirror").Scan(&fr)
		h.srv.DB.Exec(`INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, ?, ?)`, fr, "claude/"+n+"-cloud", strings.Repeat("ab", 20))
		h.srv.DB.Exec(`INSERT INTO forge_pulls (forge_repo_id, number, title, url, author, head, base) VALUES (?, 1, ?, ?, ?, ?, 'main')`,
			fr, n+"-pull", "https://"+n+"forge.lan/"+n+"/mirror/pulls/1", n+"-login", n+"-pull-branch")
		if _, err := h.srv.DB.Exec(`INSERT INTO forge_issues (forge_repo_id, number, title, url, author, labels) VALUES (?, 2, ?, ?, ?, ?)`,
			fr, n+"-issue", "https://"+n+"forge.lan/"+n+"/mirror/issues/2", n+"-login", `["`+n+`-label"]`); err != nil {
			t.Fatal(err)
		}
	}
	h.srv.runRules(context.Background())
	if n := h.count(`SELECT COUNT(DISTINCT user_id) FROM attention_items WHERE user_id IN (?, ?)`, tm.alice, tm.bob); n != 2 {
		t.Fatalf("attention items for %d members, want 2", n)
	}
	return tm
}

// routes are the server's routes for a method, as written in server.go, so
// a new one is covered without touching the tests.
func routes(t *testing.T, method string) []string {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range regexp.MustCompile(`HandleFunc\("`+method+` (/[^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		out = append(out, strings.ReplaceAll(m[1], "{$}", ""))
	}
	if len(out) < 10 {
		t.Fatalf("only %d %s routes found", len(out), method)
	}
	return out
}

// No page or API answer a member (or their token) gets says anything about
// another member beyond what the People section is meant to show.
func TestMembersSeeOnlyTheirOwn(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	ids := func(q string) []string {
		var out []string
		rows, err := tm.srv.DB.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	repoRefs := append(ids(`SELECT slug FROM repos`), ids(`SELECT id FROM repos`)...)
	other := append(append(ids(`SELECT id FROM users`), ids(`SELECT id FROM devices`)...), ids(`SELECT id FROM repos`)...)
	var paths []string
	for _, rt := range routes(t, "GET") {
		if rt == "/ui/events" {
			continue // only ever says "changed"
		}
		vals := other
		if strings.Contains(rt, "{repo}") || strings.HasPrefix(rt, "/api/v1/repos/") {
			vals = repoRefs
		}
		if !strings.Contains(rt, "{") {
			vals = []string{""}
		}
		for _, v := range vals {
			p := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(rt, v)
			paths = append(paths, p, p+"?deleted=1&all=1&show=archived&people=")
		}
	}

	for _, c := range []struct {
		name, them string
		uid        int64
	}{{"alice", "bob", tm.alice}, {"bob", "alice", tm.bob}} {
		web, tok := tm.loginAs(c.name, memberPW), tm.readToken(c.uid)
		seen := map[string]bool{}
		for _, p := range paths {
			get := map[string]func() (int, []byte){
				"session": func() (int, []byte) { code, b := tm.status(web, p); return code, []byte(b) },
				"token": func() (int, []byte) {
					req, _ := http.NewRequest("GET", tm.http.URL+p, nil)
					req.Header.Set("Authorization", "Bearer "+tok)
					resp, err := (&http.Client{CheckRedirect: web.CheckRedirect}).Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					b, _ := io.ReadAll(resp.Body)
					return resp.StatusCode, b
				},
			}
			for how, f := range get {
				code, body := f()
				if code >= 500 {
					t.Errorf("%s GET %s: %d", c.name, p, code)
				}
				if strings.HasPrefix(p, "/admin") || strings.HasPrefix(p, "/settings") || strings.HasPrefix(p, "/api/v1/export") || strings.HasPrefix(p, "/api/v1/logs") {
					if code != http.StatusNotFound {
						t.Errorf("%s (%s) GET %s: %d, want 404", c.name, how, p, code)
					}
				}
				seen[p] = seen[p] || code == 200
				// The one section that may name others: check it, then the rest.
				if i := bytes.Index(body, []byte(`id="people"`)); i >= 0 {
					end := i + bytes.Index(body[i:], []byte("\n</div>\n"))
					people := string(body[i:end])
					alone := strings.Contains(people, "Nobody else who shares") && !strings.HasPrefix(p, "/repos/shared")
					if !alone && !strings.Contains(people, c.them+"-feature") || !alone && !strings.Contains(people, c.them+"box") {
						t.Errorf("%s: People lacks %s's branch or device:\n%s", c.name, c.them, people)
					}
					for _, no := range []string{c.them + "-shared-file", c.them + "-solo"} {
						if strings.Contains(people, no) {
							t.Errorf("%s: People shows %q", c.name, no)
						}
					}
					if c.name == "bob" && (strings.Contains(people, "hush") || strings.Contains(people, "secretbox")) {
						t.Errorf("People shows a private device:\n%s", people)
					}
					body = append(append([]byte{}, body[:i]...), body[end:]...)
				}
				// The commit graph has shared copies too: branches and states.
				if i := bytes.Index(body, []byte(`id="graph-card"`)); i >= 0 {
					end := i + bytes.Index(body[i:], []byte("\n</div>\n"))
					card := body[i:end]
					if strings.HasPrefix(p, "/repos/shared") && !bytes.Contains(card, []byte(c.them+"-feature · "+c.them+"/"+c.them+"box")) {
						t.Errorf("%s GET %s: the graph lacks what %s shares", c.name, p, c.them)
					}
					for _, no := range []string{c.them + "-shared-file", c.them + "-solo", "hush", "secretbox", c.them + "forge", c.them + "-cloud", c.them + "-secret-subject"} {
						if bytes.Contains(card, []byte(no)) && (c.name == "bob" || !strings.Contains("hush secretbox", no)) {
							t.Errorf("%s GET %s: the graph shows %q", c.name, p, no)
						}
					}
					body = append(append([]byte{}, body[:i]...), body[end:]...)
				}
				if p == "/" || strings.HasPrefix(p, "/?") {
					var theirs []byte
					body = regexp.MustCompile(`(?s)<li class="callout[^"]*" data-other>.*?</li>|<span data-other[^>]*>.*?</span>`).ReplaceAllFunc(body, func(b []byte) []byte {
						theirs = append(theirs, b...)
						return nil
					})
					if p == "/" && !bytes.Contains(theirs, []byte(c.them+"-feature")) || p == "/" && !bytes.Contains(theirs, []byte(c.them+"/"+c.them+"box")) {
						t.Errorf("%s (%s): the dashboard lacks what %s shares", c.name, how, c.them)
					}
					for _, no := range []string{"-shared-file", "-solo", "hush", "secretbox"} {
						if bytes.Contains(theirs, []byte(no)) {
							t.Errorf("%s: the dashboard shows %q of %s", c.name, no, c.them)
						}
					}
				}
				if i := bytes.Index(body, []byte(c.them)); i >= 0 {
					t.Errorf("%s (%s) GET %s mentions %s: …%s…", c.name, how, p, c.them, body[max(0, i-80):min(len(body), i+80)])
				}
			}
		}
		for _, p := range []string{"/", "/devices", "/forges", "/attention", "/pulls", "/issues", "/agents", "/repos/shared", "/repos/" + c.name + "-solo", "/api/v1/status"} {
			if !seen[p] {
				t.Errorf("%s can't open %s", c.name, p)
			}
		}
		if seen["/repos/"+c.them+"-solo"] {
			t.Errorf("%s opened %s's own project", c.name, c.them)
		}
	}
}

// A member can't change anything of anyone else's through any POST route.
func TestMembersChangeOnlyTheirOwn(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	web := tm.loginAs("alice", memberPW)
	theirs := map[string][]string{}
	for k, q := range map[string]string{
		"devices":  `SELECT id FROM devices WHERE user_id = 3`,
		"forges":   `SELECT id FROM forge_accounts WHERE user_id = 3`,
		"items":    `SELECT id FROM attention_items WHERE user_id = 3`,
		"repos":    `SELECT slug FROM repos WHERE slug IN ('bob-solo', 'shared')`,
		"accounts": `SELECT id FROM users WHERE id != 2`,
	} {
		rows, err := tm.srv.DB.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			theirs[k] = append(theirs[k], s)
		}
		rows.Close()
		if len(theirs[k]) == 0 {
			t.Fatalf("no %s to try", k)
		}
	}
	if tm.bob != 3 || tm.alice != 2 {
		t.Fatal("ids moved")
	}
	tm.srv.DB.Exec(`INSERT INTO api_tokens (id, name, token_hash, scope, created_at, user_id) VALUES (77, 'bobs', 'x', 'read', 0, 3)`)
	theirs["tokens"] = []string{"77"}
	tm.srv.Offline = true // syncs start in the background

	form := url.Values{"name": {"pwned"}, "archive": {"1"}, "private": {"1"}, "host": {"evil.lan"}, "role": {"admin"}, "disable": {"1"},
		"devices": {"remove"}, "user": {"2"}, "username": {"mallory"}, "dirty_warn_days": {"9"}, "gen": {"ci_token"}, "owner": {"x"}}
	before := dbChecksum(t, tm.srv.DB)
	for _, rt := range routes(t, "POST") {
		switch {
		case !strings.Contains(rt, "{") && rt != "/settings" && !strings.HasPrefix(rt, "/admin"):
			continue // acts on the member's own account
		case strings.HasPrefix(rt, "/hooks/"), strings.HasPrefix(rt, "/setup/"), strings.HasPrefix(rt, "/reset/"):
			continue // no session involved
		}
		kind := strings.Split(rt, "/")[1]
		switch {
		case kind == "attention":
			kind = "items"
		case strings.HasPrefix(rt, "/admin/devices"):
			kind = "devices"
		case kind == "admin":
			kind = "accounts"
		case kind == "account":
			kind = "tokens"
		}
		ids := theirs[kind]
		if !strings.Contains(rt, "{") {
			ids = []string{""}
		}
		if len(ids) == 0 {
			t.Fatalf("add ids of kind %q for %s", kind, rt)
		}
		for _, id := range ids {
			if (rt == "/repos/{repo}/sharing" || rt == "/repos/{repo}/request") && id == "shared" {
				continue // her own choice there is hers: TestSharingPerRepo
			}
			p := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(rt, id)
			code, _ := tm.post(web, p, form)
			if code != http.StatusNotFound && code != http.StatusForbidden && !strings.HasPrefix(p, "/account/tokens/") {
				t.Errorf("POST %s: %d", p, code)
			}
			if after := dbChecksum(t, tm.srv.DB); after != before {
				t.Fatalf("POST %s changed the database (%d)", p, code)
			}
		}
	}
	// What is hers she can change.
	if code, _ := tm.post(web, "/repos/alice-solo/rename", url.Values{"name": {"mine"}}); code != http.StatusSeeOther {
		t.Errorf("rename own repo: %d", code)
	}
	var dev string
	tm.srv.DB.QueryRow(`SELECT id FROM devices WHERE user_id = 2 LIMIT 1`).Scan(&dev)
	if code, _ := tm.post(web, "/devices/"+dev+"/rename", url.Values{"name": {"newname"}}); code != http.StatusSeeOther ||
		tm.count(`SELECT COUNT(*) FROM devices WHERE name = 'newname'`) != 1 {
		t.Errorf("rename own device: %d", code)
	}
}

// A repo is personal or the organization's, and each person's own choice about
// their copies wins.
func TestSharingPerRepo(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	admin, alice, bob := tm.loginAs("admin", "pw"), tm.loginAs("alice", memberPW), tm.loginAs("bob", memberPW)
	id := itoa(tm.repoOf(t, "shared"))
	set := func(c *http.Client, path string, v url.Values, want int) {
		t.Helper()
		if code, _ := tm.post(c, path, v); code != want {
			t.Fatalf("POST %s %v: %d, want %d", path, v, code, want)
		}
	}
	bobSees := func(want bool, why string) {
		t.Helper()
		p := tm.get(bob, "/repos/shared")
		if strings.Contains(p, "alice") != want {
			t.Fatalf("%s: bob sees alice = %v", why, !want)
		}
		if !strings.Contains(p, `name="mine_`+id+`"`) || strings.Contains(p, `name="org_`) {
			t.Fatalf("%s: bob should have his own switch and not the organization's", why)
		}
	}
	mine, org := "mine_"+id, "org_"+id
	bobSees(true, "shared at first")
	set(alice, "/repos/shared/sharing", url.Values{mine: {"off"}}, 303)
	bobSees(false, "alice turned it off")
	if p := tm.get(alice, "/repos/shared"); !strings.Contains(p, "bob-feature") || !strings.Contains(p, ">not shared</span>") {
		t.Fatal("alice should still see bob, and that her copies aren't shared")
	}
	set(admin, "/repos/shared/sharing", url.Values{org: {"personal"}}, 303)
	set(alice, "/sharing", url.Values{mine: {"default"}}, 303)
	bobSees(false, "a personal repo")
	set(alice, "/sharing", url.Values{mine: {"on"}}, 303)
	bobSees(true, "alice shares against the default")
	if p := tm.get(alice, "/repos/shared"); strings.Contains(p, "bob-feature") {
		t.Fatal("bob made no choice on a personal repo and is still shown")
	}
	if strings.Contains(tm.get(bob, "/repos/shared"), "hush") {
		t.Fatal("a private device shown because its project is shared")
	}

	// A member can't set the default, or anything on projects they don't have.
	before := dbChecksum(t, tm.srv.DB)
	solo := itoa(tm.repoOf(t, "alice-solo"))
	set(bob, "/repos/shared/sharing", url.Values{org: {"org"}}, 303)
	set(bob, "/sharing", url.Values{org: {"org"}, "org_" + solo: {"org"}, "mine_" + solo: {"off"}}, 303)
	set(bob, "/repos/shared/sharing", url.Values{mine: {"maybe"}}, 400)
	if dbChecksum(t, tm.srv.DB) != before {
		t.Fatal("bob changed sharing that isn't his")
	}
	if n := tm.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'repo.level'`); n != 1 {
		t.Fatalf("%d audit entries for the default, want 1", n)
	}

	// Admins see everyone, private devices included, and what others don't see.
	p := tm.get(admin, "/repos/shared")
	for _, want := range []string{"alice-feature", "alice-hush-branch", "bob-feature", "bob/bobbox", ">private device</span>", ">not shared</span>", `name="` + org} {
		if !strings.Contains(p, want) {
			t.Errorf("admin's page lacks %q", want)
		}
	}
}

// Two repos that turn out to be one don't show anyone more than before.
func TestMergeKeepsSharingOff(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	ctx := context.Background()
	shared, solo := tm.repoOf(t, "shared"), tm.repoOf(t, "bob-solo")
	carol := tm.addUser("carol", RoleMember)
	// alice has shared copies in the organization's; bob also has an
	// unshared personal one; carol chose, and has no copies.
	if _, err := tm.srv.DB.Exec(`INSERT INTO repo_sharing VALUES (?, ?, 1)`, shared, carol); err != nil {
		t.Fatal(err)
	}
	want := "1:" + itoa(tm.bob) + "=0," + itoa(carol) + "=1"
	for _, x := range [][2]int64{{shared, solo}, {solo, shared}} {
		tx, err := tm.srv.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := mergeRepos(ctx, tx, x[0], []mergeCand{{id: x[1], reason: "test"}}); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := tx.QueryRow(`SELECT (SELECT org FROM repos WHERE id = ?1) || ':' ||
			(SELECT group_concat(user_id || '=' || share, ',') FROM (SELECT * FROM repo_sharing WHERE repo_id = ?1 ORDER BY user_id))`, x[0]).Scan(&got); err != nil {
			t.Fatal(err)
		}
		tx.Rollback()
		if got != want {
			t.Errorf("merge into %d: %s, want %s", x[0], got, want)
		}
	}
}

// "Show people in org" switches every page between one's own work and
// everyone's, for admins too, and takes nothing away but the view.
func TestOrgViewCheckbox(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	carol := tm.addUser("carol", RoleMember) // no devices
	tm.srv.DB.Exec(`UPDATE users SET org_view = 0`)
	tm.srv.DB.Exec(`INSERT INTO forge_accounts (id, kind, base_url, host, token_enc, created_at) VALUES (90, 'gitea', 'https://o.lan', 'o.lan', x'00', 0)`)
	tm.srv.DB.Exec(`INSERT INTO repos (id, name, slug, created_at) VALUES (900, 'listed', 'listed', 0)`)
	tm.srv.DB.Exec(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch) VALUES (90, 900, 'o/listed', 'o.lan/o/listed', 'https://o.lan/o/listed', 'main')`)
	check := func(c *http.Client, who, p string, has, hasNot []string) {
		t.Helper()
		body := tm.get(c, p)
		for _, w := range has {
			if !strings.Contains(body, w) {
				t.Errorf("%s GET %s lacks %q", who, p, w)
			}
		}
		for _, w := range hasNot {
			if strings.Contains(body, w) {
				t.Errorf("%s GET %s shows %q", who, p, w)
			}
		}
	}
	tick := func(c *http.Client, v url.Values) {
		t.Helper()
		if code, _ := tm.post(c, "/view", v); code != http.StatusSeeOther {
			t.Fatalf("POST /view: %d", code)
		}
	}
	admin, bob, cc := tm.loginAs("admin", "pw"), tm.loginAs("bob", memberPW), tm.loginAs("carol", memberPW)

	check(bob, "bob", "/", []string{"/repos/shared", "/repos/bob-solo", "bob-feature", "Show people in org"}, []string{"alice", "/repos/listed"})
	check(bob, "bob", "/repos/shared", []string{"bob-feature", "your own work"}, []string{"alice"})
	check(admin, "admin", "/", nil, []string{"/repos/shared", "alice", "bob"})
	check(admin, "admin", "/devices", nil, []string{"alicebox", "bobbox"})
	check(admin, "admin", "/attention", nil, []string{"alicebox", "bobbox"})
	check(admin, "admin", "/admin", []string{"alice", "bob"}, nil)
	check(admin, "admin", "/repos/alice-solo", []string{"your own work"}, []string{"alice-solo-branch"})
	check(cc, "carol", "/", nil, []string{"/repos/shared"})
	// The view limits no permission.
	var dev string
	tm.srv.DB.QueryRow(`SELECT id FROM devices WHERE name = 'bobbox'`).Scan(&dev)
	if code, _ := tm.post(admin, "/devices/"+dev+"/rename", url.Values{"name": {"bobbox2"}}); code != http.StatusSeeOther ||
		tm.count(`SELECT COUNT(*) FROM devices WHERE name = 'bobbox2'`) != 1 {
		t.Error("an admin in the personal view can't rename someone's device")
	}

	for _, c := range []*http.Client{admin, bob, cc} {
		tick(c, url.Values{"org": {"1"}, "back": {"/repos/shared"}})
	}
	check(bob, "bob", "/", []string{"alice/alicebox", "alice-feature", "/repos/listed"}, []string{"alice-solo", "hush", "secretbox"})
	check(bob, "bob", "/repos/shared", []string{"alice-feature"}, []string{"hush"})
	check(admin, "admin", "/", []string{"/repos/shared", "/repos/alice-solo", "alice/alicebox"}, nil)
	// An organization repo is there for someone without a copy; a personal
	// one isn't, even when its owner shares their copies.
	tm.srv.DB.Exec(`INSERT INTO repo_sharing VALUES (?, ?, 1)`, tm.repoOf(t, "alice-solo"), tm.alice)
	check(cc, "carol", "/", []string{"/repos/shared", "alice-feature", "bob-feature"}, []string{"alice-solo", "bob-solo", "hush"})
	check(cc, "carol", "/repos/shared", []string{"alice-feature", "bob-feature"}, []string{"-shared-file", "Rename", "hush"})
	if code, _ := tm.status(cc, "/repos/alice-solo"); code != http.StatusNotFound {
		t.Errorf("carol opened alice's personal repo: %d", code)
	}
	if n := tm.srv.repoVisibleTo(context.Background(), carol, tm.repoOf(t, "shared")); n {
		t.Error("carol would be notified about a repo she doesn't have")
	}
	tick(bob, url.Values{"back": {"//evil.example"}})
	check(bob, "bob", "/", nil, []string{"alice"})
}

// People shows every state a copy can be in, without file names or paths.
func TestPeopleStatuses(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	var state string
	const where = ` WHERE branch = 'alice-feature'`
	if err := tm.srv.DB.QueryRow(`SELECT state FROM checkouts` + where).Scan(&state); err != nil {
		t.Fatal(err)
	}
	var sn proto.Snapshot
	if err := json.Unmarshal([]byte(state), &sn); err != nil {
		t.Fatal(err)
	}
	sn.Counts = proto.Counts{Staged: 1, Unstaged: 2, Untracked: 3, Conflicted: 4}
	sn.Op, sn.OpBranch = "rebase", "alice-feature"
	sn.Stash = &proto.Stash{Count: 5}
	sn.Upstream = &proto.Upstream{Ref: "origin/alice-feature", Ahead: 6, Behind: 7}
	sn.Error = "fatal: /home/alice/private-path"
	sn.Worktree = &proto.Worktree{Missing: true}
	js, _ := json.Marshal(sn)
	refs, _ := json.Marshal([]proto.Branch{
		{Name: "alice-feature", OID: "a", Upstream: "origin/alice-feature", Ahead: 6},
		{Name: "side-ahead", OID: "b", Upstream: "origin/side-ahead", Ahead: 1},
		{Name: "side-local", OID: "c", Base: &proto.BranchBase{Branch: "main", OID: "x", Ahead: 2}},
		{Name: "side-merged", OID: "d", Base: &proto.BranchBase{Branch: "main", OID: "x"}},
		{Name: "side-pushed", OID: "e", Upstream: "origin/side-pushed"},
	})
	for _, q := range []struct {
		sql string
		arg []byte
	}{
		{`UPDATE repo_refs SET branches = ? WHERE (device_id, checkout_key) IN (SELECT device_id, key FROM checkouts` + where + `)`, refs},
		{`UPDATE checkouts SET state = ?` + where, js},
	} {
		if _, err := tm.srv.DB.Exec(q.sql, string(q.arg)); err != nil {
			t.Fatal(err)
		}
	}
	p := tm.get(tm.loginAs("bob", memberPW), "/repos/shared")
	for _, want := range []string{"1 staged, 2 modified, 3 untracked", "4 conflicted", "⚠ rebase", "≡ 5 stash", "↑6 unpushed", "↓7 to pull",
		"⚠ error", "dir missing", "2 other branches unpushed", `title="side-ahead, side-local"`} {
		if !strings.Contains(p, want) {
			t.Errorf("People lacks %q", want)
		}
	}
	if strings.Contains(p, "private-path") {
		t.Error("People shows the raw git error")
	}
}

func TestNotificationsGoToTheirOwner(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	got := make(chan string, 20)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path + " " + r.Header.Get("Title")
	}))
	defer ts.Close()
	ctx := context.Background()
	for uid, n := range map[int64]string{1: "admin", tm.alice: "alice", tm.bob: "bob"} {
		setUserSetting(ctx, tm.srv.DB, uid, "ntfy_url", ts.URL+"/"+n)
	}
	shared := tm.repoOf(t, "shared")
	collect := func(items []Item) []string {
		tm.srv.notify(ctx, items)
		var out []string
		for {
			select {
			case s := <-got:
				out = append(out, s)
			case <-time.After(500 * time.Millisecond):
				slices.Sort(out)
				return out
			}
		}
	}
	mine := []Item{{Subject: "checkout:1", UserID: tm.alice, RepoID: shared, Severity: "alert", Title: "hers"}}
	repo := []Item{{Subject: "repo:1", RepoID: shared, Severity: "alert", Title: "ci"}}
	if g := collect(mine); !slices.Equal(g, []string{"/alice hers"}) {
		t.Errorf("own item went to %v", g)
	}
	if g := collect(repo); !slices.Equal(g, []string{"/alice ci", "/bob ci"}) {
		t.Errorf("repo item went to %v", g)
	}
	setUserSetting(ctx, tm.srv.DB, 1, "notify_all", "1")
	if g := collect(mine); !slices.Equal(g, []string{"/admin hers", "/alice hers"}) {
		t.Errorf("with notify_all: %v", g)
	}
}

var preRE = regexp.MustCompile(`<pre class="copy">([^<]+)</pre>`)

func TestUserLifecycle(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin := h.loginAs("admin", "pw")
	path := func(body string) string {
		t.Helper()
		m := preRE.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("nothing shown:\n%s", body)
		}
		return strings.TrimPrefix(m[1], h.http.URL)
	}
	if _, b := h.post(admin, "/admin/users", url.Values{"username": {"no spaces"}}); !strings.Contains(b, "Usernames are") {
		t.Fatal("bad username accepted")
	}
	code, body := h.post(admin, "/admin/users", url.Values{"username": {"Carol"}, "role": {"member"}})
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	setup := path(body)
	if !strings.HasPrefix(setup, "/setup/") {
		t.Fatalf("setup link %q", setup)
	}
	if _, b := h.post(admin, "/admin/users", url.Values{"username": {"CAROL"}}); !strings.Contains(b, "already a user") {
		t.Fatal("duplicate accepted")
	}
	var id int64
	h.srv.DB.QueryRow(`SELECT id FROM users WHERE username = 'carol'`).Scan(&id)
	up := "/admin/users/" + itoa(id)

	jar, _ := cookiejar.New(nil)
	carol := &http.Client{Jar: jar, CheckRedirect: admin.CheckRedirect}
	h.status(carol, setup) // a preview doesn't use it up
	for pw, want := range map[string]string{"short": "at least 12", "carol is the best": "contain your username", "123456789012": "commonly used"} {
		if want == "commonly used" && !commonPasswords()[pw] {
			t.Fatalf("%q not in the list", pw)
		}
		if _, b := h.post(carol, setup, url.Values{"password": {pw}, "again": {pw}}); !strings.Contains(b, want) {
			t.Errorf("password %q: want %q", pw, want)
		}
	}
	if _, b := h.post(carol, setup, url.Values{"password": {memberPW}, "again": {"x"}}); !strings.Contains(b, "match") {
		t.Error("mismatch accepted")
	}
	if code, _ := h.post(carol, setup, url.Values{"password": {memberPW}, "again": {memberPW}}); code != http.StatusSeeOther {
		t.Fatalf("setup: %d", code)
	}
	h.get(carol, "/")
	if _, b := h.status(carol, setup); !strings.Contains(b, "doesn&#39;t work") && !strings.Contains(b, "doesn't work") {
		t.Error("link works twice")
	}

	// Her device, enrolled with a code the admin made for her.
	_, body = h.post(admin, up+"/enroll-code", nil)
	f := strings.Fields(path(body))
	if h.count(`SELECT COUNT(*) FROM enroll_codes WHERE user_id = ? AND code_hash = ?`, id, hashToken(normalizeCode(f[len(f)-1]))) != 1 {
		t.Fatalf("no code for her in %q", f)
	}
	dev := h.deviceFor(id, "c", proto.PrivacyMeta)
	fixtures.Clean(t, dev.root, "carols")
	dev.sync(t)
	tok := h.readToken(id)

	// Disabled: nothing of hers works; enabled: her device does again.
	h.post(admin, up+"/disable", url.Values{"disable": {"1"}})
	if code, _ := h.status(carol, "/"); code != http.StatusSeeOther {
		t.Errorf("disabled session: %d", code)
	}
	if _, err := dev.cl.Heartbeat(context.Background(), dev.st, nil); err == nil {
		t.Error("disabled user's device accepted")
	}
	req, _ := http.NewRequest("GET", h.http.URL+"/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("disabled user's token: %d", resp.StatusCode)
	}
	if code, _ := h.post(carol, "/login", url.Values{"username": {"carol"}, "password": {memberPW}}); code != 200 {
		t.Errorf("disabled login: %d", code)
	}
	h.post(admin, up+"/disable", url.Values{"disable": {"0"}})
	if _, err := dev.cl.Heartbeat(context.Background(), dev.st, nil); err != nil {
		t.Errorf("enabled device: %v", err)
	}

	// Reset: the old password and sessions stop at once; a second link
	// replaces the first.
	carol = h.loginAs("carol", memberPW)
	_, body = h.post(admin, up+"/reset", nil)
	first := path(body)
	_, body = h.post(admin, up+"/reset", nil)
	second := path(body)
	if code, _ := h.status(carol, "/"); code != http.StatusSeeOther {
		t.Error("session survived a reset")
	}
	if code, _ := h.post(carol, "/login", url.Values{"username": {"carol"}, "password": {memberPW}}); code != 200 {
		t.Error("old password works after a reset")
	}
	newPW := "another fine passphrase"
	if _, b := h.post(carol, first, url.Values{"password": {newPW}, "again": {newPW}}); !strings.Contains(b, "replaced") {
		t.Error("replaced link still works")
	}
	if code, _ := h.post(carol, second, url.Values{"password": {newPW}, "again": {newPW}}); code != http.StatusSeeOther {
		t.Errorf("second link: %d", code)
	}

	// Temporary password: nothing but the account page until it's changed.
	_, body = h.post(admin, up+"/reset", url.Values{"mode": {"temp"}})
	temp := path(body)
	carol = h.loginAs("carol", temp)
	if resp, err := carol.Get(h.http.URL + "/"); err != nil || resp.Header.Get("Location") != "/account" {
		t.Errorf("temporary password opens the dashboard: %v", err)
	}
	h.get(carol, "/account")
	if code, _ := h.post(carol, "/account/password", url.Values{"current": {temp}, "password": {memberPW}, "again": {memberPW}}); code != http.StatusSeeOther {
		t.Errorf("change temporary password: %d", code)
	}
	h.get(carol, "/")

	// Deleting her with her devices removes what they reported.
	if _, b := h.post(admin, up+"/delete", nil); !strings.Contains(b, "Choose what happens") {
		t.Error("deleted without deciding about devices")
	}
	h.post(admin, up+"/delete", url.Values{"devices": {"remove"}})
	if n := h.count(`SELECT (SELECT COUNT(*) FROM users WHERE id = ?1) + (SELECT COUNT(*) FROM devices) + (SELECT COUNT(*) FROM checkouts) + (SELECT COUNT(*) FROM repos)`, id); n != 0 {
		t.Errorf("%d rows left after delete", n)
	}
	for _, a := range []string{"user.create", "user.disable", "user.enable", "user.reset", "user.delete", "login.fail", "password.set"} {
		if h.count(`SELECT COUNT(*) FROM audit_log WHERE action = ?`, a) == 0 {
			t.Errorf("no %s in the audit log", a)
		}
	}
	h.get(admin, "/admin?who=carol&action=user.reset")
}

func TestLastAdminAndConfirm(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin := h.loginAs("admin", "pw")
	if _, b := h.post(admin, "/admin/users/1/role", url.Values{"role": {"member"}}); !strings.Contains(b, "your own account") {
		t.Error("admin demoted themselves")
	}
	id := h.addUser("dora", RoleAdmin)
	up := "/admin/users/" + itoa(id)
	// An admin who can't sign in doesn't count as one left.
	h.srv.DB.Exec(`UPDATE users SET password_hash = '!' WHERE id = 1`)
	for p, v := range map[string]url.Values{"/role": {"role": {"member"}}, "/disable": {"disable": {"1"}}, "/delete": {"devices": {"remove"}}} {
		if _, b := h.post(admin, up+p, v); !strings.Contains(b, "last admin") {
			t.Errorf("%s: last admin removed", p)
		}
	}
	h.srv.DB.Exec(`UPDATE users SET password_hash = ? WHERE id = 1`, hashPassword("pw"))

	// Long after signing in, the password is asked for again.
	h.srv.DB.Exec(`UPDATE sessions SET auth_at = 0`)
	h.post(admin, up+"/role", url.Values{"role": {"member"}})
	if h.count(`SELECT COUNT(*) FROM users WHERE role = 'admin'`) != 2 {
		t.Fatal("role changed without confirming")
	}
	if _, b := h.post(admin, "/admin/confirm", url.Values{"next": {up}, "password": {"nope"}}); !strings.Contains(b, "Wrong password") {
		t.Error("wrong password confirmed")
	}
	h.post(admin, "/admin/confirm", url.Values{"next": {up}, "password": {"pw"}})
	h.post(admin, up+"/role", url.Values{"role": {"member"}})
	if h.count(`SELECT COUNT(*) FROM users WHERE role = 'admin'`) != 1 {
		t.Error("role not changed after confirming")
	}
	// An admin's API token doesn't open the admin pages.
	req, _ := http.NewRequest("GET", h.http.URL+"/admin", nil)
	req.Header.Set("Authorization", "Bearer "+h.readToken(1))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 404 {
		t.Errorf("/admin with a token: %d", resp.StatusCode)
	}
}

func TestLoginThrottle(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.addUser("erin", RoleMember)
	req := httptest.NewRequest("POST", "/login", nil)
	for i := range freePerUser + 1 {
		if u, wait, _ := h.srv.checkLogin(req, "erin", "wrong"); u != nil || wait != 0 {
			t.Fatalf("attempt %d: %v %v", i, u, wait)
		}
	}
	if u, wait, _ := h.srv.checkLogin(req, "erin", memberPW); u != nil || wait <= 0 {
		t.Fatalf("not throttled: %v %v", u, wait)
	}
	// Someone else, and erin from elsewhere, still get in.
	if u, _, _ := h.srv.checkLogin(req, "admin", "pw"); u == nil {
		t.Error("another user is locked out")
	}
	far := httptest.NewRequest("POST", "/login", nil)
	far.RemoteAddr = "198.51.100.7:1"
	if u, _, _ := h.srv.checkLogin(far, "erin", memberPW); u == nil {
		t.Error("another address is locked out")
	}
}

// Upgrading a server from before accounts: everything becomes the admin's.
func TestUpgradeToAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`)
	names, _ := filepath.Glob("migrations/*.sql")
	for _, p := range names {
		if n := filepath.Base(p); n < "0012" {
			b, _ := os.ReadFile(p)
			if err := applyMigration(ctx, db, n, string(b)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range []string{
		`INSERT INTO sessions VALUES ('` + hashToken("old") + `', 99999999999)`,
		`INSERT INTO devices (id, name, token_hash, created_at) VALUES ('d', 'box', 'h', 0)`,
		`INSERT INTO api_tokens (name, token_hash, scope, created_at) VALUES ('t', 'th', 'read', 0)`,
		`INSERT INTO forge_accounts (kind, base_url, host, token_enc, created_at) VALUES ('gitea', 'https://g', 'g', x'', 0)`,
		`INSERT INTO settings VALUES ('ntfy_url', 'https://ntfy.example/t'), ('notify_min', 'warn'), ('ci_token', 'c')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"sessions", "devices", "api_tokens", "forge_accounts"} {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM ` + tb + ` WHERE user_id = 1`).Scan(&n)
		if n != 1 {
			t.Errorf("%s: %d rows owned by the admin", tb, n)
		}
	}
	s := &Server{DB: db}
	if s.userSetting(ctx, 1, "ntfy_url") != "https://ntfy.example/t" || s.userSetting(ctx, 1, "notify_min") != "warn" || getSetting(ctx, db, "ci_token") != "c" {
		t.Error("settings not carried over")
	}
	// A browser that was signed in stays so.
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "old"})
	if u := s.sessionUser(r); !u.Admin() {
		t.Error("old session lost")
	}
	// The variable sets the password once and never again.
	if name, err := SetInitialAdminPassword(ctx, db, "", "first"); err != nil || name != "admin" {
		t.Fatalf("%q %v", name, err)
	}
	if name, err := SetInitialAdminPassword(ctx, db, "", "second"); err != nil || name != "" {
		t.Fatalf("password set twice: %q %v", name, err)
	}
	if u, _, _ := s.checkLoginForTest("admin", "first"); u == nil {
		t.Error("first password doesn't work")
	}
	// Locked out: the command line gives a link.
	var out bytes.Buffer
	if err := AdminCommand(ctx, db, []string{"reset-password", "admin"}, &out); err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`/reset/([0-9a-f]{64})`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("no link: %s", &out)
	}
	if u, _ := s.userForLink(ctx, "reset", m[1]); u == nil {
		t.Error("command line link doesn't work")
	}
	if need, _ := NeedsAdminPassword(ctx, db); need {
		t.Error("a restart now would bring the environment's password back")
	}
}

func (s *Server) checkLoginForTest(name, pw string) (*User, time.Duration, error) {
	return s.checkLogin(httptest.NewRequest("POST", "/login", nil), name, pw)
}

func TestLinkSecretsStayOutOfLogs(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]string{"/setup/abc": "/setup/…", "/reset/abc": "/reset/…", "/repos/x": "/repos/x"} {
		if got := loggedPath(p); got != want {
			t.Errorf("%s logged as %s", p, got)
		}
	}
}

func TestPeopleBranchPoints(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uids := map[string]int64{"ann": h.addUser("ann", RoleMember), "ben": h.addUser("ben", RoleMember)}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := fixtures.Clean(t, root, "seed")
	fixtures.Git(t, seed, "branch", "-M", "main")
	fixtures.Git(t, root, "clone", "-q", "--bare", seed, origin)
	fixtures.Git(t, seed, "remote", "add", "origin", origin)
	devs := map[string]*device{}
	for n, uid := range uids {
		d := h.deviceFor(uid, n, proto.PrivacyMeta)
		devs[n] = d
		fixtures.Git(t, d.root, "clone", "-q", origin, "proj")
		p := filepath.Join(d.root, "proj")
		fixtures.Git(t, p, "remote", "add", "gh", "git@github.com:org/proj.git")
		fixtures.Git(t, p, "switch", "-qc", "topic")
		fixtures.Write(t, filepath.Join(p, n), n)
		fixtures.Git(t, p, "add", ".")
		fixtures.Git(t, p, "commit", "-qm", "work of "+n)
	}
	for i := range 3 {
		fixtures.Write(t, filepath.Join(seed, "m"), fmt.Sprint(i))
		fixtures.Git(t, seed, "add", ".")
		fixtures.Git(t, seed, "commit", "-qm", "main moves")
	}
	fixtures.Git(t, seed, "push", "-q", "origin", "main")
	fixtures.Git(t, filepath.Join(devs["ann"].root, "proj"), "fetch", "-q", "origin")
	for _, d := range devs {
		d.sync(t)
	}
	h.srv.DB.Exec(`UPDATE repos SET org = 1`)
	h.srv.DB.Exec(`UPDATE users SET org_view = 1`)
	page := h.get(h.loginAs("ben", memberPW), "/repos/proj")
	for _, want := range []string{"3 behind", "up to date", "different commits", "never pushed", ">ann<", ">ben<"} {
		if !strings.Contains(strings.ReplaceAll(page, " <span class=\"small muted\">you</span>", ""), want) {
			t.Errorf("People lacks %q", want)
		}
	}
	if strings.Contains(page, "work of ann") {
		t.Error("another person's commit message shown")
	}
	if p := h.get(h.loginAs("ben", memberPW), "/repos/proj?people=active"); !strings.Contains(p, "topic") {
		t.Error("active filter hides fresh work")
	}
}

// In the organization view, a repo's graph and the agents page have the
// agents of everyone who shares, without paths or commit messages.
func TestOrgAgentsAndGraph(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	now := time.Now().Unix()
	const agent = `json_set(state, '$.agent', json('{"tool":"claude","confidence":"high","source":"marker","session_id":"sess-1"}'))`
	for _, b := range []string{"alice-feature", "alice-hush-branch", "alice-solo-branch", "bob-feature"} {
		if _, err := tm.srv.DB.Exec(`UPDATE checkouts SET agent_tool = 'claude', last_activity = ?, state = `+agent+` WHERE branch = ?`, now, b); err != nil {
			t.Fatal(err)
		}
	}
	tm.addUser("carol", RoleMember)
	tm.srv.DB.Exec(`UPDATE users SET org_view = 1`)
	bob, carol := tm.loginAs("bob", memberPW), tm.loginAs("carol", memberPW)
	never := []string{"alice-secret-subject", "alice-solo", "hush", "secretbox", "sess-1", "alice-shared-file"}
	check := func(who, page string, has, hasNot []string) {
		t.Helper()
		for _, w := range has {
			if !strings.Contains(page, w) {
				t.Errorf("%s: lacks %q", who, w)
			}
		}
		for _, w := range hasNot {
			if strings.Contains(page, w) {
				t.Errorf("%s: shows %q", who, w)
			}
		}
	}
	both := []string{"At work now", "graph-mini", "checked out on alice/alicebox", "alice/alicebox", "bobbox"}
	check("bob's agents", tm.get(bob, "/agents"), append(both, "bob-secret-subject"), never)
	check("carol's agents", tm.get(carol, "/agents"), append(both, "bob/bobbox"), append(never, "bob-secret-subject"))
	var oid string // alice's own commit
	if err := tm.srv.DB.QueryRow(`SELECT substr(json_extract(state, '$.head.oid'), 1, 8) FROM checkouts WHERE branch = 'alice-feature'`).Scan(&oid); err != nil || len(oid) != 8 {
		t.Fatal(oid, err)
	}
	check("bob's graph", tm.get(bob, "/repos/shared/graph"), []string{oid, "alice-feature · alice/alicebox", "bob-secret-subject"}, never)
	check("carol's graph", tm.get(carol, "/repos/shared/graph"), []string{"alice-feature · alice/alicebox", "bob-feature · bob/bobbox"}, append(never, "bob-secret-subject"))
	admin := tm.get(tm.loginAs("admin", "pw"), "/agents")
	check("admin's agents", admin, []string{"alice-feature", "bob-feature", "/repos/alice-solo", "alice-hush-branch"}, nil)

	// Unshared, and the personal view.
	tm.srv.DB.Exec(`INSERT INTO repo_sharing VALUES (?, ?, 0)`, tm.repoOf(t, "shared"), tm.alice)
	for _, p := range []string{"/agents", "/repos/shared", "/repos/shared/graph"} {
		check("bob, alice not sharing: "+p, tm.get(bob, p), nil, []string{"alice", oid})
	}
	tm.srv.DB.Exec(`DELETE FROM repo_sharing`)
	tm.srv.DB.Exec(`UPDATE users SET org_view = 0`)
	for _, p := range []string{"/agents", "/repos/shared", "/repos/shared/graph"} {
		check("bob, personal: "+p, tm.get(bob, p), []string{"bob-feature"}, []string{"alice", oid})
	}
}

func TestRequestToShareRepo(t *testing.T) {
	t.Parallel()
	tm := newTeam(t)
	admin, alice, bob := tm.loginAs("admin", "pw"), tm.loginAs("alice", memberPW), tm.loginAs("bob", memberPW)
	ask := func(c *http.Client, path string, v url.Values, want int) {
		t.Helper()
		if code, _ := tm.post(c, path, v); code != want {
			t.Fatalf("POST %s: %d, want %d", path, code, want)
		}
	}
	last := func() string {
		var id string
		tm.srv.DB.QueryRow(`SELECT id FROM repo_requests ORDER BY id DESC LIMIT 1`).Scan(&id)
		return id
	}
	ask(bob, "/repos/alice-solo/request", nil, http.StatusNotFound)
	ask(alice, "/repos/alice-solo/request", url.Values{"note": {"we all need this"}}, 303)
	ask(alice, "/repos/alice-solo/request", url.Values{"note": {"again"}}, 303)
	if n := tm.count(`SELECT COUNT(*) FROM repo_requests WHERE note = 'we all need this'`); n != 1 {
		t.Fatalf("%d requests, want the first", n)
	}
	ask(bob, "/admin/requests/"+last(), url.Values{"approve": {"1"}}, http.StatusNotFound)
	if p := tm.get(admin, "/admin"); !strings.Contains(p, "we all need this") || !strings.Contains(p, `organization">1</span>`) {
		t.Fatal("the request isn't on /admin, with a count in the menu")
	}
	if strings.Contains(tm.get(bob, "/"), "alice-solo") {
		t.Fatal("bob sees a repo that was only asked for")
	}

	ask(admin, "/admin/requests/"+last(), nil, 303)
	if p := tm.get(alice, "/repos/alice-solo"); !strings.Contains(p, "declined") || !strings.Contains(p, "Ask again") {
		t.Fatal("alice isn't told it was declined")
	}
	ask(alice, "/repos/alice-solo/request", nil, 303)
	ask(alice, "/repos/alice-solo/request", url.Values{"cancel": {"1"}}, 303)
	if n := tm.count(`SELECT COUNT(*) FROM repo_requests`); n != 0 {
		t.Fatal("not withdrawn")
	}
	ask(alice, "/repos/alice-solo/request", nil, 303)
	ask(admin, "/admin/requests/"+last(), url.Values{"approve": {"1"}}, 303)
	if p := tm.get(bob, "/repos/alice-solo"); !strings.Contains(p, "alice-solo-branch") {
		t.Fatal("approved, and bob can't see it")
	}
	if tm.srv.openRequests(context.Background()) != 0 {
		t.Fatal("still open")
	}
	ask(admin, "/admin/requests/"+last(), nil, 303) // answered already: no change
	if n := tm.count(`SELECT COUNT(*) FROM repos WHERE org = 1 AND slug = 'alice-solo'`); n != 1 {
		t.Fatal("a late answer undid it")
	}
}

func TestRenameUser(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	web := h.loginAs("admin", "pw")
	if p := h.get(&http.Client{}, "/login"); !strings.Contains(p, `value="admin"`) {
		t.Error("the default username isn't filled in")
	}
	form := func(name, pw string) url.Values { return url.Values{"new_username": {name}, "current": {pw}} }
	for _, bad := range []url.Values{form("jake", "wrong"), form("no spaces", "pw"), form("x", "pw"), form("pw", "pw")} {
		if _, b := h.post(web, "/account/username", bad); !strings.Contains(b, `role="alert"`) {
			t.Errorf("%v: accepted", bad)
		}
	}
	if code, _ := h.post(web, "/account/username", form("Jake", "pw")); code != http.StatusSeeOther {
		t.Fatalf("rename: %d", code)
	}
	if p := h.get(web, "/account"); !strings.Contains(p, "<strong>jake</strong>") {
		t.Fatal("the session ended, or shows the old name")
	}
	// Signed out, nothing tells the name; the old one no longer works.
	if p := h.get(&http.Client{}, "/login"); strings.Contains(p, "jake") || strings.Contains(p, `value="admin"`) {
		t.Error("the sign-in page gives the username away")
	}
	for _, name := range []string{"admin", ""} {
		if _, b := h.post(&http.Client{}, "/login", url.Values{"username": {name}, "password": {"pw"}}); !strings.Contains(b, "Wrong username") {
			t.Errorf("signed in as %q", name)
		}
	}
	h.get(h.loginAs("jake", "pw"), "/")
	if n := h.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'user.rename' AND target = 'jake' AND detail = 'was admin'`); n != 1 {
		t.Error("not in the audit log")
	}

	// Others: by an admin, not by themselves, never to a name in use.
	ann := h.addUser("ann", RoleMember)
	h.addUser("ben", RoleMember)
	if code, _ := h.post(h.loginAs("ann", memberPW), "/account/username", form("anna", memberPW)); code != http.StatusNotFound {
		t.Errorf("a member renamed themselves: %d", code)
	}
	at := "/admin/users/" + itoa(ann) + "/username"
	if _, b := h.post(web, at, form("BEN", "")); !strings.Contains(b, "already a user") {
		t.Error("two users named ben")
	}
	if code, _ := h.post(web, at, form("anna", "")); code != http.StatusSeeOther {
		t.Errorf("admin renames ann: %d", code)
	}
	h.get(h.loginAs("anna", memberPW), "/")
}

// The first admin can be named at setup.
func TestAdminNameFromEnvironment(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.srv.DB.Exec(`UPDATE users SET password_hash = ''`)
	if _, err := SetInitialAdminPassword(ctx, h.srv.DB, "not ok!", "x"); err == nil {
		t.Fatal("bad name accepted")
	}
	if name, err := SetInitialAdminPassword(ctx, h.srv.DB, "Jake", "x"); err != nil || name != "jake" {
		t.Fatalf("%q %v", name, err)
	}
	if name, _ := SetInitialAdminPassword(ctx, h.srv.DB, "other", "y"); name != "" {
		t.Fatal("set again after the first start")
	}
}
