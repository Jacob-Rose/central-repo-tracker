package proto

import (
	"fmt"
	"strings"
)

// maxListed is how many file names a tooltip has room for.
const maxListed = 20

// ConflictedText lists the files with conflicts, one a line. "" when their
// names aren't known.
func (s *Snapshot) ConflictedText() string {
	return s.filesText([]fileGroup{{"Conflicted", s.Counts.Conflicted, func(xy string) (byte, bool) { return 0, conflictedXY(xy) }}})
}

// DirtyText lists the other uncommitted files, grouped and counted as in
// Counts: one both staged and modified since is under each. "" when their
// names aren't known.
func (s *Snapshot) DirtyText() string {
	tracked := func(i int) func(string) (byte, bool) {
		return func(xy string) (byte, bool) {
			return xy[i], xy != "??" && !conflictedXY(xy) && xy[i] != '.'
		}
	}
	return s.filesText([]fileGroup{
		{"Staged", s.Counts.Staged, tracked(0)},
		{"Modified", s.Counts.Unstaged, tracked(1)},
		{"Untracked", s.Counts.Untracked, func(xy string) (byte, bool) { return 0, xy == "??" }},
	})
}

type fileGroup struct {
	name  string
	count int
	// in reports whether a file with these status codes belongs, and which
	// code says what happened to it there.
	in func(xy string) (code byte, ok bool)
}

func conflictedXY(xy string) bool {
	return strings.Contains(xy, "U") || xy == "AA" || xy == "DD"
}

func (s *Snapshot) filesText(groups []fileGroup) string {
	var b strings.Builder
	left, more := maxListed, 0
	for _, g := range groups {
		n := 0
		for _, f := range s.Files {
			if len(f.XY) != 2 || strings.HasPrefix(f.Path, "h:") { // hashed: says nothing to a reader
				continue
			}
			code, ok := g.in(f.XY)
			if !ok || left == 0 {
				continue
			}
			if n == 0 {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(g.name + ":")
			}
			n++
			left--
			b.WriteString("\n  " + f.Path)
			switch code {
			case 'A':
				b.WriteString(" (new)")
			case 'D':
				b.WriteString(" (deleted)")
			case 'R':
				b.WriteString(" (renamed)")
			}
		}
		more += max(0, g.count-n) // also those the agent left out
	}
	if b.Len() == 0 {
		return ""
	}
	if more > 0 {
		fmt.Fprintf(&b, "\n…and %d more", more)
	}
	return b.String()
}

// GoneText says what a deleted upstream means for the branch that had it, as
// of the last fetch. base is where the branch left the default branch; nil if
// unknown.
func (u *Upstream) GoneText(base *BranchBase) string {
	t := u.Ref + " was deleted on the remote."
	switch {
	case base == nil:
	case base.Ahead == 0:
		t += "\nAll of this branch's commits are on " + base.Branch + "."
	case base.Ahead == 1:
		t += "\n1 commit here isn't on " + base.Branch + ", unless it was squash-merged."
	default:
		t += fmt.Sprintf("\n%d commits here aren't on %s, unless they were squash-merged.", base.Ahead, base.Branch)
	}
	return t
}
