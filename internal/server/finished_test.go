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

func TestFinished(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const day = 24 * time.Hour
	pushed := func(c *Checkout) { c.Snap.Upstream = &proto.Upstream{Ref: "origin/x"} }
	merged := func(c *Checkout) { c.MergedPR = 12 }
	for _, tc := range []struct {
		name  string
		quiet time.Duration
		set   []func(*Checkout)
		want  string
	}{
		{"just pushed", time.Minute, []func(*Checkout){pushed}, ""},
		{"pushed, pull request open", 3 * day, []func(*Checkout){pushed}, ""},
		{"pushed, long untouched", 9 * day, []func(*Checkout){pushed}, "pushed, untouched for 9d"},
		{"merged, still at work", time.Minute, []func(*Checkout){pushed, merged}, ""},
		{"merged", 3 * time.Hour, []func(*Checkout){pushed, merged}, "#12 merged"},
		{"merged, remote branch deleted", 3 * time.Hour, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Snap.Upstream.Gone = true }}, "#12 merged"},
		{"remote branch deleted, not known merged", 9 * day, []func(*Checkout){pushed, func(c *Checkout) { c.Snap.Upstream.Gone = true }}, ""},
		{"never pushed", 9 * day, nil, ""},
		{"unpushed commit", 9 * day, []func(*Checkout){pushed, func(c *Checkout) { c.Snap.Upstream.Ahead = 1 }}, ""},
		{"merged, then changed", 9 * day, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Snap.Counts.Untracked = 1 }}, ""},
		{"locked", 9 * day, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Snap.Worktree = &proto.Worktree{Locked: true} }}, ""},
		{"rebase in progress", 9 * day, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Snap.Op = "rebase" }}, ""},
		{"main checkout", 9 * day, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Kind = string(proto.KindMain) }}, ""},
		{"offline drive", 9 * day, []func(*Checkout){pushed, merged, func(c *Checkout) { c.Status = "offline" }}, ""},
	} {
		c := &Checkout{Kind: string(proto.KindLinkedWorktree), Status: "live", LastAct: now.Add(-tc.quiet).Unix()}
		for _, f := range tc.set {
			f(c)
		}
		if got := c.finished(now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRemoveCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range [][3]string{
		{"~/code/app", "~/wt/app-x", "git -C ~/code/app worktree remove ~/wt/app-x"},
		{"~/my code/app", "~/my wt/it's", `git -C ~/'my code/app' worktree remove ~/'my wt/it'\''s'`},
		{`~\code\app`, `C:\wt\x`, `git -C ~\code\app worktree remove C:\wt\x`},
		{"", "/wt/x;reboot", "git worktree remove '/wt/x;reboot'"},
		{"app", "app-x", ""}, // paths hidden
	} {
		if got := removeCommand(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%q %q: %s, want %s", tc[0], tc[1], got, tc[2])
		}
	}
}

// Finished worktrees are one quiet item per device, which stays dismissed
// until there is a new one.
func TestFinishedWorktreesItem(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	ctx := context.Background()
	main := fixtures.Clean(t, d.root, "app")
	oid := map[string]string{}
	for _, n := range []string{"one", "two", "three"} {
		wt := filepath.Join(d.root, "app-"+n)
		fixtures.Git(t, main, "worktree", "add", "-q", "-b", "claude/"+n, wt)
		fixtures.Commit(t, wt, n+".txt", n)
		oid[n] = strings.TrimSpace(fixtures.Git(t, wt, "rev-parse", "HEAD"))
	}
	d.sync(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.srv.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE checkouts SET last_activity = ?`, time.Now().Add(-3*time.Hour).Unix())
	var fr int64
	if err := h.srv.DB.QueryRow(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch)
		VALUES (?, ?, 'me/app', 'github.example/me/app', '', 'main') RETURNING id`,
		h.addForge(t, "github", "https://github.example", "x"), h.repoOf(t, "app")).Scan(&fr); err != nil {
		t.Fatal(err)
	}
	merge := func(n int, name string) {
		t.Helper()
		exec(`INSERT INTO forge_merges (forge_repo_id, number, head, head_oid, landed_oid, merged_at) VALUES (?, ?, ?, ?, 'ff', 1)`,
			fr, n, "claude/"+name, oid[name])
		h.srv.runRules(ctx)
	}
	open := func() string { return openItems(t, h)[ruleFinished] }

	h.srv.runRules(ctx)
	if got := open(); got != "" {
		t.Fatalf("before any merge: %q", got)
	}
	merge(1, "one")
	merge(2, "two")
	if got := open(); !strings.HasPrefix(got, "2 finished worktrees on ") {
		t.Fatalf("after two merges: %q", got)
	}
	web := h.login()
	page := h.get(web, "/attention")
	for _, want := range []string{"claude/one (#1 merged)", "claude/two (#2 merged)", "git-ignored files", "worktree remove"} {
		if !strings.Contains(page, want) {
			t.Errorf("attention page misses %q", want)
		}
	}
	if strings.Contains(page, "claude/three") {
		t.Error("unmerged worktree listed")
	}
	if _, done, _ := strings.Cut(h.get(web, "/agents"), ">Finished "); !strings.Contains(done, "claude/one") || strings.Contains(done, "claude/three") {
		t.Error("agents page: wrong worktrees under Finished")
	}

	exec(`UPDATE attention_items SET dismissed = 1 WHERE rule = ?`, ruleFinished)
	fixtures.Git(t, main, "worktree", "remove", filepath.Join(d.root, "app-one"))
	d.sync(t)
	h.srv.runRules(ctx)
	if got := open(); got != "" {
		t.Errorf("removing one brought the dismissed item back: %q", got)
	}
	exec(`UPDATE checkouts SET last_activity = ?`, time.Now().Add(-3*time.Hour).Unix())
	merge(3, "three")
	if got := open(); !strings.HasPrefix(got, "2 finished worktrees on ") {
		t.Errorf("a newly finished one: %q", got)
	}
}
