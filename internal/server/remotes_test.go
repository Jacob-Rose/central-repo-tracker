package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestPerRemoteStatus(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "proj")
	// Second remote (a Gitea copy) that got the initial push, then fell behind.
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	fixtures.Git(t, d.root, "init", "-q", "--bare", mirror)
	fixtures.Git(t, clone, "remote", "add", "gitea", mirror)
	fixtures.Git(t, clone, "push", "-q", "gitea", "main")
	fixtures.Commit(t, clone, "README.md", "one")
	fixtures.Commit(t, clone, "README.md", "two")
	fixtures.Git(t, clone, "push", "-q", "origin", "main") // only origin gets them
	fixtures.Git(t, clone, "switch", "-q", "-c", "feature")
	fixtures.Commit(t, clone, "README.md", "feature work")
	fixtures.Git(t, clone, "push", "-q", "-u", "origin", "feature")
	d.sync(t)

	cos, err := h.srv.loadCheckouts(context.Background(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var c *Checkout
	for _, x := range cos {
		if x.Name == "proj" {
			c = x
		}
	}
	if c == nil {
		t.Fatal("checkout missing")
	}
	got := map[string]RemoteStatus{}
	for _, rs := range c.RemoteStatuses() {
		got[rs.Name] = rs
	}
	if o := got["origin"]; o.Head != "✓" || o.Present != 2 || o.Ahead != 0 {
		t.Errorf("origin: %+v", o)
	}
	g := got["gitea"]
	if g.Head != "not pushed" || g.Present != 1 || len(g.Unpushed) != 1 || g.Unpushed[0] != "main ↑2" || len(g.Missing) != 1 {
		t.Errorf("gitea: %+v", g)
	}

	var id int64
	h.srv.DB.QueryRow(`SELECT repo_id FROM checkouts WHERE name = 'proj'`).Scan(&id)
	page := h.get(h.login(), "/repos/"+itoa(id))
	for _, want := range []string{"Pushed to each remote", "not pushed", "main ↑2"} {
		if !strings.Contains(page, want) {
			t.Errorf("repo page missing %q", want)
		}
	}
	if !strings.Contains(h.get(h.login(), "/"), "not pushed gitea") {
		t.Error("dashboard lacks the gitea badge")
	}
}

// Each fact about how far the current branch is pushed gets one badge, and
// others are told the same.
func TestPushBadges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "proj")
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	fixtures.Git(t, d.root, "init", "-q", "--bare", mirror)
	fixtures.Git(t, clone, "remote", "add", "gitea", mirror)
	fixtures.Git(t, clone, "push", "-q", "gitea", "main")
	texts := func(bs []Badge) string {
		var out []string
		for _, b := range bs {
			out = append(out, b.Text)
		}
		return strings.Join(out, ", ")
	}
	check := func(step, want, shared, rule string) {
		t.Helper()
		d.sync(t)
		h.srv.DB.Exec(`UPDATE checkouts SET last_activity = 1`)
		cos, err := h.srv.loadCheckouts(ctx, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cos {
			if c.Name == "proj" && texts(c.Badges()) != want {
				t.Errorf("%s: %q, want %q", step, texts(c.Badges()), want)
			}
		}
		rows, err := h.srv.sharedCopies(withViewer(ctx, &User{ID: 1, Role: RoleAdmin}), 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Name == "proj" && texts(r.Badges) != shared {
				t.Errorf("%s: others see %q, want %q", step, texts(r.Badges), shared)
			}
		}
		items, err := h.srv.evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, it := range items {
			if it.Rule == "never_pushed" || it.Rule == "unpushed" {
				got += it.Rule
			}
		}
		if got != rule {
			t.Errorf("%s: rule %q, want %q", step, got, rule)
		}
	}
	fixtures.Git(t, clone, "switch", "-q", "-c", "feature")
	check("no commits", "✓ clean", "nothing beyond main", "")
	fixtures.Commit(t, clone, "README.md", "work")
	check("on no remote", "branch never pushed", "branch never pushed", "never_pushed")
	fixtures.Git(t, clone, "push", "-q", "origin", "feature")
	check("pushed without -u", "not pushed gitea", "✓ in sync", "")
	fixtures.Commit(t, clone, "README.md", "more")
	check("then committed to", "↑1 unpushed, not pushed gitea", "↑1 unpushed", "unpushed")
	fixtures.Git(t, clone, "branch", "spare")
	check("another local branch", "↑1 unpushed, not pushed gitea, 1 local-only branch", "↑1 unpushed, 1 other branch unpushed", "unpushed")
}

// Two remotes no forge covers (bare repos here): the server compares them
// from the device's remote-tracking refs, shows it on the repo page, and
// raises remotes_diverged once they've disagreed past the grace period.
func TestRemotesInSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	d := h.device("laptop", proto.PrivacyMeta)
	clone, _ := fixtures.WithUpstream(t, d.root, "proj")
	nas := filepath.Join(t.TempDir(), "nas.git")
	fixtures.Git(t, d.root, "init", "-q", "--bare", nas)
	fixtures.Git(t, clone, "remote", "add", "nas", nas)
	fixtures.Git(t, clone, "push", "-q", "nas", "main")
	// A feature branch only on origin is not a problem.
	fixtures.Git(t, clone, "push", "-q", "origin", "main:feature")
	fixtures.Commit(t, clone, "README.md", "one")
	fixtures.Commit(t, clone, "README.md", "two")
	fixtures.Commit(t, clone, "README.md", "three")
	fixtures.Git(t, clone, "push", "-q", "origin", "main")
	d.sync(t)

	id := h.repoOf(t, "proj")
	cos, err := h.srv.loadCheckouts(ctx, id, false)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := loadRemoteIndex(ctx, h.srv.DB)
	if err != nil {
		t.Fatal(err)
	}
	for _, ri := range cos[0].Remotes {
		if ri.Heads["main"] == "" {
			t.Errorf("device didn't report %s's tips: %+v", ri.Name, ri)
		}
	}
	rs := h.srv.remoteSync(ctx, ix, id, cos)
	if rs == nil || len(rs.Remotes) != 2 || rs.Default != "main" {
		t.Fatalf("remote sync: %+v", rs)
	}
	out := rs.OutOfSync()
	if len(out) != 1 || out[0].Name != "main" {
		t.Fatalf("out of sync: %+v", out)
	}
	var nasCell SyncCell
	for i, r := range rs.Remotes {
		if r.Name() == "nas" {
			nasCell = out[0].Cells[i]
		}
	}
	if nasCell.Behind != 3 || nasCell.Text != "↓3" || nasCell.Hint != "git push nas main" {
		t.Errorf("nas cell: %+v", nasCell)
	}

	page := h.get(h.login(), "/repos/"+itoa(id))
	for _, want := range []string{"Remotes in sync", "↓3", "git push nas main"} {
		if !strings.Contains(page, want) {
			t.Errorf("repo page missing %q", want)
		}
	}

	// Within the grace period: nothing yet. Past it: flagged.
	items, err := h.srv.evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if it := findRule(items, "remotes_diverged"); it != nil {
		t.Fatalf("raised inside the grace period: %+v", it)
	}
	h.srv.DB.Exec(`UPDATE remote_divergence SET since = since - 13*3600`)
	items, _ = h.srv.evaluate(ctx)
	it := findRule(items, "remotes_diverged")
	if it == nil || it.Severity != "warn" || !strings.Contains(it.Title, "nas") || !strings.Contains(it.Title, "nas is 3 commits behind origin") ||
		it.Hint != "git push nas main" {
		t.Fatalf("remotes_diverged: %+v", it)
	}

	// Pushed: in sync, the item and its tracking row go away.
	fixtures.Git(t, clone, "push", "-q", "nas", "main")
	d.sync(t)
	items, _ = h.srv.evaluate(ctx)
	if it := findRule(items, "remotes_diverged"); it != nil {
		t.Errorf("still raised after pushing: %+v", it)
	}
	if n := h.count(`SELECT COUNT(*) FROM remote_divergence`); n != 0 {
		t.Errorf("%d divergence rows left", n)
	}
}

func TestShortDur(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{8 * time.Hour: "8h", 90 * time.Minute: "1h30m", 45 * time.Minute: "45m"} {
		if got := shortDur(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

func findRule(items []Item, rule string) *Item {
	for i := range items {
		if items[i].Rule == rule {
			return &items[i]
		}
	}
	return nil
}

// Diverged remotes, a lagging pull mirror, and a missing default branch, from
// forge data alone.
func TestBuildRemoteSyncForges(t *testing.T) {
	t.Parallel()
	ix := &remoteIndex{repos: []*forgeRef{
		{id: 1, account: 1, host: "github.com", fullName: "me/p", norm: "github.com/me/p", defaultBranch: "main", repoID: 7, branchesAt: 1},
		{id: 2, account: 2, host: "nas", fullName: "me/p", norm: "nas/me/p", repoID: 7, branchesAt: 1, mirror: true, mirrorInterval: 3600},
		{id: 3, account: 3, host: "gitlab.com", fullName: "me/p", norm: "gitlab.com/me/p", repoID: 7, branchesAt: 1},
	}}
	rel := map[[2]string]relation{{"c3", "c1"}: {2, 0}, {"c3", "x9"}: {1, 4}}
	rs := buildRemoteSync(syncInput{
		ix: ix, repoID: 7,
		branches: map[int64]map[string]string{
			1: {"main": "c3", "dev": "d1", "only-gh": "z"},
			2: {"main": "c1", "dev": "d1"},
			3: {"dev": "x9"},
		},
		relate: func(a, b string) (relation, bool) {
			if r, ok := rel[[2]string{a, b}]; ok {
				return r, true
			}
			if r, ok := rel[[2]string{b, a}]; ok {
				return relation{r.behind, r.ahead}, true
			}
			return relation{}, false
		},
	})
	if rs == nil || rs.Default != "main" || len(rs.Branches) != 2 {
		t.Fatalf("%+v", rs)
	}
	main := rs.Branches[0]
	if main.Name != "main" || main.Lead != 0 {
		t.Fatalf("main: %+v", main)
	}
	// Originals first, mirrors last: github, gitlab, nas.
	if c := main.Cells[2]; c.Text != "↓2" || c.Class != "info" || !strings.Contains(c.Title, "every 1h)") {
		t.Errorf("lagging mirror: %+v", c)
	}
	if c := main.Cells[1]; !c.Missing || !c.Counted {
		t.Errorf("default branch missing on gitlab: %+v", c)
	}
	dev := rs.Branches[1]
	if dev.Name != "dev" || dev.InSync {
		t.Fatalf("dev: %+v", dev)
	}
	// d1 vs x9 unrelated in the data: not compared yet.
	if c := dev.Cells[1]; !strings.HasPrefix(c.Text, "≠") {
		t.Errorf("dev on gitlab: %+v", c)
	}
}

// A copy that holds the default branch under the old name (master on the NAS,
// main on GitHub) is compared on that branch, not reported missing.
func TestDefaultBranchUnderOtherName(t *testing.T) {
	t.Parallel()
	ix := &remoteIndex{repos: []*forgeRef{
		{id: 1, host: "github.com", fullName: "me/p", norm: "github.com/me/p", defaultBranch: "main", repoID: 7, branchesAt: 1},
		{id: 2, host: "nas", fullName: "me/p", norm: "nas/me/p", repoID: 7, branchesAt: 1},
		{id: 3, host: "silo", fullName: "me/p", norm: "silo/me/p", repoID: 7, branchesAt: 1},
	}}
	rs := buildRemoteSync(syncInput{ix: ix, repoID: 7,
		branches: map[int64]map[string]string{1: {"main": "c3"}, 2: {"master": "c3"}, 3: {"master": "c1"}},
		relate: func(a, b string) (relation, bool) {
			if a == "c3" && b == "c1" {
				return relation{ahead: 2}, true
			}
			return relation{}, false
		},
	})
	main := rs.Branches[0]
	if c := main.Cells[1]; c.Text != "✓ as master" || c.Counted {
		t.Errorf("same commits under master: %+v", c)
	}
	if c := main.Cells[2]; c.Text != "master ↓2" || !c.Counted {
		t.Errorf("behind under master: %+v", c)
	}
}
