package localui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Each fact about how far the current branch is pushed gets one badge.
func TestPushBadges(t *testing.T) {
	fixtures.Isolate(t)
	st, err := agent.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	st.AddRoot(agent.Root{Path: root, Privacy: proto.PrivacyMeta})
	clone, _ := fixtures.WithUpstream(t, root, "proj")
	mirror := filepath.Join(t.TempDir(), "m.git")
	fixtures.Git(t, root, "init", "-q", "--bare", mirror)
	fixtures.Git(t, clone, "remote", "add", "gitea", mirror)
	fixtures.Git(t, clone, "push", "-q", "gitea", "main")
	ui, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	ui.Coll.Resolve = nil
	check := func(step, want string) {
		t.Helper()
		v, err := ui.load(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range v.Items {
			if it.Name == "proj" {
				var got []string
				for _, b := range it.Problems {
					got = append(got, b.Text)
				}
				if s := strings.Join(got, ", "); s != want {
					t.Errorf("%s: %q, want %q", step, s, want)
				}
				return
			}
		}
		t.Fatal("proj not listed")
	}
	fixtures.Git(t, clone, "switch", "-q", "-c", "feature")
	check("no commits", "✓ clean")
	fixtures.Commit(t, clone, "README.md", "work")
	check("on no remote", "branch never pushed")
	fixtures.Git(t, clone, "push", "-q", "origin", "feature")
	check("pushed without -u", "not pushed gitea")
	fixtures.Commit(t, clone, "README.md", "more")
	check("then committed to", "↑1 unpushed, not pushed gitea")
	fixtures.Git(t, clone, "push", "-q", "-u", "origin", "feature")
	fixtures.Git(t, clone, "push", "-q", "gitea", "feature")
	check("on both", "✓ clean")
}
