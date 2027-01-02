package proto

import (
	"fmt"
	"strings"
	"testing"
)

func TestFilesText(t *testing.T) {
	s := Snapshot{
		Counts: Counts{Staged: 2, Unstaged: 2, Untracked: 1, Conflicted: 2},
		Files: []FileEntry{{Path: "both.go", XY: "MM"}, {Path: "gone.go", XY: ".D"}, {Path: "new.go", XY: "A."},
			{Path: "notes.txt", XY: "??"}, {Path: "x.go", XY: "UU"}, {Path: "y.go", XY: "AA"}},
	}
	if got, want := s.DirtyText(), "Staged:\n  both.go\n  new.go (new)\nModified:\n  both.go\n  gone.go (deleted)\nUntracked:\n  notes.txt"; got != want {
		t.Errorf("dirty:\n%s\nwant:\n%s", got, want)
	}
	if got, want := s.ConflictedText(), "Conflicted:\n  x.go\n  y.go"; got != want {
		t.Errorf("conflicted:\n%s\nwant:\n%s", got, want)
	}

	many := Snapshot{Counts: Counts{Unstaged: 30, Untracked: 5}}
	for i := range 30 {
		many.Files = append(many.Files, FileEntry{Path: fmt.Sprintf("f%02d", i), XY: ".M"})
	}
	if got := many.DirtyText(); strings.Count(got, "\n  ") != maxListed || !strings.HasSuffix(got, "\n…and 15 more") {
		t.Errorf("long list:\n%s", got)
	}

	for _, s := range []Snapshot{{Counts: Counts{Unstaged: 1}},
		{Counts: Counts{Unstaged: 1}, Files: []FileEntry{{Path: "h:0123", XY: ".M"}}}} {
		if got := s.DirtyText(); got != "" {
			t.Errorf("names unknown, got %q", got)
		}
	}
}

func TestGoneText(t *testing.T) {
	u := Upstream{Ref: "origin/fix", Gone: true}
	for want, base := range map[string]*BranchBase{
		"origin/fix was deleted on the remote.":    nil,
		"All of this branch's commits are on main": {Branch: "main"},
		"1 commit here isn't on main":              {Branch: "main", Ahead: 1},
		"3 commits here aren't on main":            {Branch: "main", Ahead: 3},
	} {
		if got := u.GoneText(base); !strings.Contains(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
