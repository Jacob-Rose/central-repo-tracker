package server

import (
	"context"
	"os"
	"path/filepath"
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
