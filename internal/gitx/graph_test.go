package gitx_test

import (
	"context"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

func TestGraph(t *testing.T) {
	fixtures.Isolate(t)
	ctx := context.Background()
	if g, err := gitx.Graph(ctx, fixtures.Init(t, t.TempDir(), "empty"), 10, true); err != nil || g != nil {
		t.Fatalf("unborn: %v %v", g, err)
	}

	dir := fixtures.Clean(t, t.TempDir(), "repo")
	fixtures.Git(t, dir, "checkout", "-qb", "feature")
	fixtures.Commit(t, dir, "a.txt", "feature work")
	fixtures.Git(t, dir, "checkout", "-q", "main")
	fixtures.Commit(t, dir, "b.txt", "main work")
	fixtures.Git(t, dir, "merge", "-q", "--no-ff", "-m", "merge feature", "feature")

	g, err := gitx.Graph(ctx, dir, 10, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 4 {
		t.Fatalf("got %d commits: %+v", len(g), g)
	}
	if g[0].Subject != "merge feature" || len(g[0].Parents) != 2 || g[0].At == 0 {
		t.Fatalf("newest: %+v", g[0])
	}
	if g[3].Subject != "initial" || len(g[3].Parents) != 0 {
		t.Fatalf("oldest: %+v", g[3])
	}
	// Without subjects (privacy level meta), and bounded.
	g, err = gitx.Graph(ctx, dir, 2, false)
	if err != nil || len(g) != 2 || g[0].Subject != "" || g[0].OID == "" {
		t.Fatalf("no subjects: %+v %v", g, err)
	}
}
