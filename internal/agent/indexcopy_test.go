package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

func indexCopiesFor(t *testing.T) (*indexCopies, string, string) {
	t.Helper()
	fixtures.Isolate(t)
	repo := fixtures.Clean(t, realPath(t.TempDir()), "repo")
	x := newIndexCopies(filepath.Join(t.TempDir(), "copies"))
	x.slow = 0 // every status counts as slow
	return x, repo, filepath.Join(repo, ".git")
}

func TestIndexCopyLeavesTheRepoAlone(t *testing.T) {
	x, repo, gitDir := indexCopiesFor(t)
	// Hooks and split indexes are ways git could write to the repo after all.
	fixtures.Git(t, repo, "config", "core.splitIndex", "true")
	ran := filepath.Join(t.TempDir(), "ran")
	hook := filepath.Join(gitDir, "hooks", "post-index-change")
	fixtures.Write(t, hook, "#!/bin/sh\ntouch '"+filepath.ToSlash(ran)+"'\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(gitDir, "index")
	want, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(index)
	for i := range 3 {
		if _, err := x.status(ctx, repo, gitDir); err != nil {
			t.Fatal(err)
		}
		if _, ok := x.byPath[repo]; !ok {
			t.Fatalf("status %d: no copy", i)
		}
		// Out of date again, so that each status writes the copy back.
		now := time.Now().Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(filepath.Join(repo, "README.md"), now, now); err != nil {
			t.Fatal(err)
		}
	}
	copied, err := os.Stat(x.byPath[repo].file)
	if err != nil {
		t.Fatal(err)
	}
	if copied.ModTime().Equal(before.ModTime()) {
		t.Error("the copy was never refreshed, so it saves nothing")
	}
	got, _ := os.ReadFile(index)
	after, _ := os.Stat(index)
	if !bytes.Equal(got, want) || !sameIndex(before, after) {
		t.Error("the repository's index was written")
	}
	if shared, _ := filepath.Glob(filepath.Join(gitDir, "sharedindex.*")); len(shared) != 0 {
		t.Errorf("left %v in the git dir", shared)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the user's post-index-change hook ran")
	}
}

// Through a copy, status says what it says without: after edits, and after
// the index itself changed, which makes the copy stale.
func TestIndexCopySeesEveryChange(t *testing.T) {
	x, repo, gitDir := indexCopiesFor(t)
	readme := filepath.Join(repo, "README.md")
	steps := []struct {
		name string
		do   func()
	}{
		{"clean", func() {}},
		{"edit", func() { fixtures.Write(t, readme, "edited\n") }},
		{"new file", func() { fixtures.Write(t, filepath.Join(repo, "new.txt"), "x\n") }},
		{"add", func() { fixtures.Git(t, repo, "add", "-A") }},
		{"edit after add", func() { fixtures.Write(t, readme, "again!\n") }},
		{"commit", func() { fixtures.Git(t, repo, "commit", "-qam", "all") }},
		{"soft reset", func() { fixtures.Git(t, repo, "reset", "-q", "--soft", "HEAD~1") }},
		{"delete", func() { os.Remove(readme) }},
	}
	for _, s := range steps {
		s.do()
		for i := range 2 { // the first may make the copy the second uses
			got, err := x.status(ctx, repo, gitDir)
			if err != nil {
				t.Fatalf("%s: %v", s.name, err)
			}
			want, err := gitx.GetStatus(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Entries) != len(want.Entries) || got.OID != want.OID {
				t.Fatalf("%s, status %d: got %+v, want %+v", s.name, i, got, want)
			}
			for j := range want.Entries {
				if got.Entries[j] != want.Entries[j] {
					t.Errorf("%s, status %d: got %+v, want %+v", s.name, i, got.Entries[j], want.Entries[j])
				}
			}
		}
	}
}

// A file changed right after the index was written, to the same size and with
// the same timestamp, is one only the index's own time gives away.
func TestIndexCopyKeepsTheIndexTime(t *testing.T) {
	x, repo, gitDir := indexCopiesFor(t)
	index := filepath.Join(gitDir, "index")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	readme := filepath.Join(repo, "README.md")
	fixtures.Write(t, readme, "one\n")
	if err := os.Chtimes(readme, at, at); err != nil {
		t.Fatal(err)
	}
	fixtures.Git(t, repo, "config", "core.trustctime", "false")
	fixtures.Git(t, repo, "add", "README.md")
	fixtures.Git(t, repo, "commit", "-qm", "one")
	f, err := os.OpenFile(readme, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("two\n")
	f.Close()
	for _, p := range []string{readme, index} {
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		st, err := x.status(ctx, repo, gitDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Entries) != 1 || !st.Entries[0].Unstaged() {
			t.Errorf("status %d missed the edit: %+v", i, st.Entries)
		}
	}
}
