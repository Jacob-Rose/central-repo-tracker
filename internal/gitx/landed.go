package gitx

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// OpBranch is the branch a rebase in gitDir is rewriting (short name), or "".
// HEAD is detached while rebasing, so this is the only place the branch shows.
func OpBranch(gitDir string) string {
	for _, d := range []string{"rebase-merge", "rebase-apply"} {
		b, err := os.ReadFile(filepath.Join(gitDir, d, "head-name"))
		if err == nil {
			return strings.TrimPrefix(strings.TrimSpace(string(b)), "refs/heads/")
		}
	}
	return ""
}

// LandingRefs lists the refs work in a repo lands on: the default branch
// (from origin/HEAD, else main or master) and its remote-tracking ref.
func LandingRefs(ctx context.Context, dir string) []string {
	var refs []string
	name := ""
	if out, err := Run(ctx, dir, "symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil {
		remote := strings.TrimSpace(string(out))
		refs = append(refs, remote)
		name = strings.TrimPrefix(remote, "refs/remotes/origin/")
	}
	cands := []string{"main", "master"}
	if name != "" {
		cands = []string{name}
	}
	for _, c := range cands {
		if refExists(ctx, dir, "refs/heads/"+c) {
			return append([]string{"refs/heads/" + c}, refs...)
		}
	}
	return refs
}

func refExists(ctx context.Context, dir, ref string) bool {
	_, err := Run(ctx, dir, "rev-parse", "-q", "--verify", ref+"^{commit}")
	return err == nil
}

// committedSince reports whether rev is a commit other than oid made at or
// after since.
func committedSince(ctx context.Context, dir, rev, oid string, since int64) bool {
	out, err := Run(ctx, dir, "log", "-1", "--format=%H %ct", rev)
	if err != nil {
		return false
	}
	h, ct, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	t, _ := strconv.ParseInt(ct, 10, 64)
	return h != oid && t >= since
}

// Landed reports whether the work a checkout of branch had when last seen
// (HEAD at oid, at unix time since, dirty or not) has landed on one of onto,
// a list of refs from LandingRefs. dir is any checkout of the repo.
//
// Uncommitted work only counts as landed if it was committed afterwards: the
// branch (or what a landing ref merged from it) moved past oid, with a commit
// made at or after since. Otherwise the branch landing proves nothing about
// the changes on top.
func Landed(ctx context.Context, dir, branch, oid string, dirty bool, since int64, onto []string) bool {
	if len(onto) == 0 {
		return false
	}
	if !dirty && oid != "" {
		for _, o := range onto {
			if _, err := Run(ctx, dir, "merge-base", "--is-ancestor", oid, o); err == nil {
				return true
			}
		}
	}
	if branch == "" {
		return false
	}
	ref := "refs/heads/" + branch
	if refExists(ctx, dir, ref) {
		if dirty && !committedSince(ctx, dir, ref, oid, since) {
			return false
		}
		for _, o := range onto {
			// Every commit on the branch is on o, by patch, so rebases and
			// cherry-picks count.
			out, err := Run(ctx, dir, "cherry", o, ref)
			if err == nil && !strings.Contains("\n"+string(out), "\n+") {
				return true
			}
		}
		return false
	}
	// The branch is gone (pruned after merging): look for its merge in the
	// landing branches' reflogs since it was last seen.
	for _, o := range onto {
		if !strings.HasPrefix(o, "refs/heads/") {
			continue
		}
		out, err := Run(ctx, dir, "reflog", "show", "--date=unix", "--format=%gd%x00%gs%x00%H%x00%P", o, "--")
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Split(line, "\x00")
			if len(f) != 4 {
				continue
			}
			at := f[0][strings.LastIndexByte(f[0], '{')+1:]
			t, _ := strconv.ParseInt(strings.TrimSuffix(at, "}"), 10, 64)
			if t < since {
				break // newest first
			}
			if !strings.HasPrefix(f[1], "merge "+branch+":") {
				continue
			}
			merged := f[2] // fast-forward: the branch tip itself
			if ps := strings.Fields(f[3]); !strings.HasSuffix(f[1], ": Fast-forward") && len(ps) == 2 {
				merged = ps[1]
			}
			if !dirty || committedSince(ctx, dir, merged, oid, since) {
				return true
			}
		}
	}
	return false
}
