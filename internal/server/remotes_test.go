package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestPerRemoteStatus(t *testing.T) {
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
