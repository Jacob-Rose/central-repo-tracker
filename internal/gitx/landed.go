package gitx

import (
	"context"
	"fmt"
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

// AnyChange, in place of a blob ID in LandedFiles, accepts any landed change to
// the path: for a conflicted file, whose content was never the work itself.
const AnyChange = "*"

// Deleted, in place of a blob ID in LandedFiles, stands for a deleted file.
const Deleted = "-"

// maxLandingLog bounds how far back LandedFiles looks.
const maxLandingLog = 5000

// LandedCommits reports whether every commit up to oid is on one of onto (refs
// from LandingRefs), itself or as the same patch: rebases and cherry-picks count.
func LandedCommits(ctx context.Context, dir, oid string, onto []string) bool {
	for _, o := range onto {
		if _, err := Run(ctx, dir, "merge-base", "--is-ancestor", oid, o); err == nil {
			return true
		}
		if out, err := Run(ctx, dir, "cherry", o, oid); err == nil && !strings.Contains("\n"+string(out), "\n+") {
			return true
		}
	}
	return false
}

// LandedFiles reports whether each file (path → blob ID) is, with exactly that
// content, in a commit that is on one of onto and not in oid's history.
func LandedFiles(ctx context.Context, dir, oid string, onto []string, files map[string]string) bool {
	if len(files) == 0 {
		return true
	}
	if oid == "" || len(onto) == 0 {
		return false
	}
	args := append([]string{"log", "-m", "--raw", "-z", "--no-abbrev", "--no-renames", "--no-show-signature", "--format=",
		"-n", strconv.Itoa(maxLandingLog), "^" + oid}, onto...)
	out, err := Run(ctx, dir, append(args, "--")...)
	if err != nil {
		return false
	}
	found := map[string]bool{}
	// ":<mode> <mode> <old> <new> <status>", then the path.
	recs := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(recs); i++ {
		f := strings.Fields(recs[i])
		if len(f) != 5 || f[0][0] != ':' {
			continue
		}
		i++
		blob := f[3]
		if f[4] == "D" {
			blob = Deleted
		}
		if want, ok := files[recs[i]]; ok && (want == blob || want == AnyChange) {
			found[recs[i]] = true
		}
	}
	return len(found) == len(files)
}

// HashFiles returns the blob ID each file in dir would have if added now, line
// ending conversion included. Nothing is written. LFS is left out: its filter
// would store a copy of the file.
func HashFiles(ctx context.Context, dir string, paths []string) ([]string, error) {
	var out []string
	for len(paths) > 0 {
		n, size := 0, 0
		for n < len(paths) && (n == 0 || size+len(paths[n]) < 8000) { // Windows caps a command line at 32K
			size += len(paths[n]) + 3
			n++
		}
		b, err := run(ctx, dir, []string{"GIT_OPTIONAL_LOCKS=0"},
			[]string{"--no-optional-locks", "-c", "filter.lfs.clean=", "-c", "filter.lfs.process=", "-c", "filter.lfs.required=false"},
			append([]string{"hash-object", "--"}, paths[:n]...)...)
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(string(b))
		if len(ids) != n {
			return nil, fmt.Errorf("git hash-object: %d IDs for %d files", len(ids), n)
		}
		out = append(out, ids...)
		paths = paths[n:]
	}
	return out, nil
}
