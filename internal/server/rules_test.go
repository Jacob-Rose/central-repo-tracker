package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func openItems(t *testing.T, h *harness) map[string]string {
	t.Helper()
	rows, err := h.srv.DB.Query(`SELECT rule, title FROM attention_items WHERE resolved_at IS NULL AND dismissed = 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var r, title string
		rows.Scan(&r, &title)
		m[r] += title + "\n"
	}
	return m
}

func TestRules(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	ctx := context.Background()

	// Uncommitted for 30 days (file mtime in the past).
	old := fixtures.Clean(t, d.root, "old-work")
	f := filepath.Join(old, "draft.md")
	fixtures.Write(t, f, "draft")
	past := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(f, past, past)

	// Agent worktree whose directory gets deleted with work in it.
	_, wt, _, _ := fixtures.Worktrees(t, d.root, "agentic")

	// Repo with a remote whose branch was never pushed, plus a local-only branch.
	np := fixtures.Clean(t, d.root, "never-pushed")
	fixtures.Git(t, np, "remote", "add", "origin", "git@github.com:me/never-pushed.git")
	fixtures.Git(t, np, "branch", "experiment")

	d.sync(t)
	os.RemoveAll(wt)
	d.sync(t)

	// Pretend the never-pushed checkout has been idle for a while.
	h.srv.DB.Exec(`UPDATE checkouts SET last_activity = ? WHERE name = 'never-pushed'`, past.Unix())

	h.srv.runRules(ctx)
	items := openItems(t, h)
	if !strings.Contains(items["dirty_long"], "old-work") {
		t.Errorf("dirty_long missing: %v", items)
	}
	if !strings.Contains(items["worktree_missing_work"], "agentic-wt-agent") {
		t.Errorf("missing worktree with work not flagged: %v", items)
	}
	if !strings.Contains(items["never_pushed"], "never-pushed") {
		t.Errorf("never_pushed missing: %v", items)
	}
	if !strings.Contains(items["local_branches"], "never-pushed") {
		t.Errorf("local_branches missing: %v", items)
	}
	if strings.Contains(items["dirty_long"], "never-pushed") {
		t.Error("clean repo flagged dirty")
	}

	// Dismiss the dirty_long item: hidden until the checkout's state changes.
	var id int64
	h.srv.DB.QueryRow(`SELECT id FROM attention_items WHERE rule = 'dirty_long'`).Scan(&id)
	h.srv.DB.Exec(`UPDATE attention_items SET dismissed = 1 WHERE id = ?`, id)
	h.srv.runRules(ctx)
	if _, ok := openItems(t, h)["dirty_long"]; ok {
		t.Fatal("dismissed item came back without a state change")
	}
	fixtures.Write(t, filepath.Join(old, "more.md"), "more")
	d.sync(t)
	h.srv.runRules(ctx)
	if _, ok := openItems(t, h)["dirty_long"]; !ok {
		t.Fatal("dismissed item should resurface after the state changed")
	}

	// Committing resolves it.
	fixtures.Git(t, old, "add", ".")
	fixtures.Git(t, old, "commit", "-qm", "done")
	d.sync(t)
	h.srv.runRules(ctx)
	if _, ok := openItems(t, h)["dirty_long"]; ok {
		t.Fatal("dirty_long not resolved after commit")
	}

	web := h.login()
	page := h.get(web, "/attention")
	if !strings.Contains(page, "agentic-wt-agent") {
		t.Error("attention page missing item")
	}
	h.get(web, "/settings")
}

// A worktree pruned after its branch landed isn't "disappeared with work",
// even if the last snapshot the server got was dirty; one thrown away is.
func TestDeletedWorktreeWhoseBranchLanded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	main := fixtures.Clean(t, d.root, "app")
	landed := filepath.Join(d.root, "app-landed")
	lost := filepath.Join(d.root, "app-lost")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "landed", landed)
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "lost", lost)
	for _, wt := range []string{landed, lost} {
		fixtures.Write(t, filepath.Join(wt, filepath.Base(wt)+".txt"), "work\n")
		fixtures.Git(t, wt, "add", ".")
	}
	d.sync(t)

	// Committed, merged and pruned before the agent saw it clean.
	fixtures.Git(t, landed, "commit", "-qm", "landed work")
	fixtures.Git(t, main, "merge", "-q", "--ff-only", "landed")
	fixtures.Git(t, main, "worktree", "remove", "--force", landed)
	fixtures.Git(t, main, "branch", "-D", "landed")
	fixtures.Git(t, main, "worktree", "remove", "--force", lost)
	d.sync(t)

	h.srv.runRules(context.Background())
	got := openItems(t, h)["deleted_with_work"]
	if !strings.Contains(got, "app-lost") || strings.Contains(got, "app-landed") {
		t.Fatalf("deleted_with_work: %q", got)
	}
	page := h.get(h.login(), "/repos/"+strconv.FormatInt(h.repoOf(t, "app"), 10)+"?deleted=1")
	if !strings.Contains(page, ">landed<") {
		t.Error("repo page doesn't mark the landed worktree")
	}
}

// The alert for a deleted worktree goes away by itself once the same files
// reach the default branch from somewhere else.
func TestDeletedWorktreeWhoseFilesLandLater(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	main := fixtures.Clean(t, d.root, "app")
	wt := filepath.Join(d.root, "wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "--detach", wt)
	fixtures.Write(t, filepath.Join(wt, "new.txt"), "work\n")
	d.sync(t)
	fixtures.Git(t, main, "worktree", "remove", "--force", wt)
	d.sync(t)
	h.srv.runRules(context.Background())
	if got := openItems(t, h)["deleted_with_work"]; got == "" {
		t.Fatal("no alert for the deleted worktree")
	}
	fixtures.Write(t, filepath.Join(main, "new.txt"), "work\n")
	fixtures.Git(t, main, "add", ".")
	fixtures.Git(t, main, "commit", "-qm", "work")
	d.sync(t)
	h.srv.runRules(context.Background())
	if got := openItems(t, h)["deleted_with_work"]; got != "" {
		t.Fatalf("alert still open: %q", got)
	}
}

// The alert for lost work says what it was, where, and what can be done.
func TestDeletedText(t *testing.T) {
	t.Parallel()
	const oid = "05b15033baf63f1c458171fd065013750225779b"
	seen := time.Now().Add(-16 * time.Hour).Unix()
	base := func(kind proto.CheckoutKind) *Checkout {
		c := &Checkout{Kind: string(kind), Path: "/tmp/scratch/wt", ObservedAt: seen, UpdatedAt: seen + 120}
		c.Snap.Head = proto.Head{OID: oid, Detached: true}
		return c
	}
	for _, tc := range []struct {
		name         string
		c            func() *Checkout
		title, hint  string
		want, absent []string
	}{
		{"temporary worktree, no branch", func() *Checkout {
			c := base(proto.KindLinkedWorktree)
			c.Snap.Worktree = &proto.Worktree{Ephemeral: true}
			c.Snap.Counts = proto.Counts{Unstaged: 22, Untracked: 1}
			return c
		}, "Temporary worktree disappeared with uncommitted changes", "",
			[]string{"22 modified, 1 untracked; not on a branch, at commit 05b15033.", "Last change reported 16h ago, found missing 2m later.",
				"Was at /tmp/scratch/wt", "can't be restored"}, []string{"fsck", "commits"}},
		{"staged files in an agent's worktree", func() *Checkout {
			c := base(proto.KindLinkedWorktree)
			c.AgentTool = "t3code"
			c.Snap.Head = proto.Head{OID: oid, Branch: "docs"}
			c.Snap.Counts = proto.Counts{Staged: 1}
			return c
		}, "t3code worktree disappeared with uncommitted changes", "git fsck --lost-found", []string{"on branch docs"}, nil},
		{"unpushed commits in a worktree", func() *Checkout {
			c := base(proto.KindLinkedWorktree)
			c.Snap.Counts = proto.Counts{Unstaged: 1}
			c.Snap.Upstream = &proto.Upstream{Ahead: 2}
			return c
		}, "Worktree disappeared with uncommitted changes and unpushed commits", "git branch recovered-05b15033 " + oid,
			[]string{"2 unpushed commits", "should still be in the main checkout", "can't be restored"}, nil},
		{"a whole clone", func() *Checkout {
			c := base(proto.KindMain)
			c.Snap.Counts = proto.Counts{Staged: 1}
			c.Snap.Upstream = &proto.Upstream{Ahead: 1}
			return c
		}, "Checkout disappeared with uncommitted changes and unpushed commits", "",
			[]string{"lost unless another copy"}, []string{"main checkout", "fsck"}},
	} {
		title, detail, hint := deletedText(tc.c())
		if title != tc.title || hint != tc.hint {
			t.Errorf("%s: title %q, hint %q", tc.name, title, hint)
		}
		for _, w := range tc.want {
			if !strings.Contains(detail, w) {
				t.Errorf("%s: detail lacks %q:\n%s", tc.name, w, detail)
			}
		}
		for _, w := range tc.absent {
			if strings.Contains(detail, w) {
				t.Errorf("%s: detail has %q:\n%s", tc.name, w, detail)
			}
		}
	}
}
