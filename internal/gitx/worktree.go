package gitx

import (
	"bytes"
	"context"
	"strings"
)

type Worktree struct {
	Path       string
	HEAD       string
	Branch     string // full refname, "" if detached
	Bare       bool
	Detached   bool
	Locked     bool
	LockReason string
	Prunable   bool
}

// ListWorktrees runs `git worktree list --porcelain -z`. The first entry is the
// main worktree.
func ListWorktrees(ctx context.Context, dir string) ([]Worktree, error) {
	out, err := Run(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return ParseWorktrees(out), nil
}

func ParseWorktrees(out []byte) []Worktree {
	var wts []Worktree
	var cur *Worktree
	for _, f := range bytes.Split(out, []byte{0}) {
		field := string(f)
		if field == "" { // blank field ends a record
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(field, " ")
		if key == "worktree" {
			wts = append(wts, Worktree{Path: val})
			cur = &wts[len(wts)-1]
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			cur.HEAD = val
		case "branch":
			cur.Branch = val
		case "bare":
			cur.Bare = true
		case "detached":
			cur.Detached = true
		case "locked":
			cur.Locked, cur.LockReason = true, val
		case "prunable":
			cur.Prunable = true
		}
	}
	return wts
}
