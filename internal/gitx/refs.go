package gitx

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Ref is a local branch or remote-tracking ref.
type Ref struct {
	Name         string // full refname
	OID          string
	Upstream     string // full refname of upstream, if any
	Ahead        int
	Behind       int
	UpstreamGone bool
	CommittedAt  int64
}

func (r Ref) Short() string {
	for _, p := range []string{"refs/heads/", "refs/remotes/"} {
		if strings.HasPrefix(r.Name, p) {
			return strings.TrimPrefix(r.Name, p)
		}
	}
	return r.Name
}

// ListRefs returns refs/heads and refs/remotes for a repo.
func ListRefs(ctx context.Context, dir string) ([]Ref, error) {
	out, err := Run(ctx, dir, "for-each-ref",
		"--format=%(refname)%00%(objectname)%00%(upstream)%00%(upstream:track)%00%(committerdate:unix)",
		"refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}
	return ParseRefs(out)
}

func ParseRefs(out []byte) ([]Ref, error) {
	var refs []Ref
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		f := strings.Split(string(line), "\x00")
		if len(f) != 5 {
			return nil, fmt.Errorf("for-each-ref: bad line %q", line)
		}
		r := Ref{Name: f[0], OID: f[1], Upstream: f[2]}
		r.CommittedAt, _ = strconv.ParseInt(f[4], 10, 64)
		parseTrack(f[3], &r)
		if strings.HasSuffix(r.Name, "/HEAD") && strings.HasPrefix(r.Name, "refs/remotes/") {
			continue // symbolic origin/HEAD
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// parseTrack handles "[ahead 1, behind 2]", "[ahead 1]", "[behind 2]", "[gone]", "".
func parseTrack(s string, r *Ref) {
	s = strings.Trim(s, "[]")
	if s == "" {
		return
	}
	if s == "gone" {
		r.UpstreamGone = true
		return
	}
	for _, part := range strings.Split(s, ", ") {
		var n int
		if _, err := fmt.Sscanf(part, "ahead %d", &n); err == nil {
			r.Ahead = n
		} else if _, err := fmt.Sscanf(part, "behind %d", &n); err == nil {
			r.Behind = n
		}
	}
}

// StashTimes returns stash entry commit times (unix), newest first.
func StashTimes(ctx context.Context, dir string) ([]int64, error) {
	out, err := Run(ctx, dir, "stash", "list", "--format=%ct")
	if err != nil {
		return nil, err
	}
	var ts []int64
	for _, l := range strings.Fields(string(out)) {
		if n, err := strconv.ParseInt(l, 10, 64); err == nil {
			ts = append(ts, n)
		}
	}
	return ts, nil
}

// RootCommits returns the parentless commits reachable from HEAD, sorted.
// Returns nil (no error) for an unborn branch.
func RootCommits(ctx context.Context, dir string) ([]string, error) {
	out, err := Run(ctx, dir, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		if strings.Contains(err.Error(), "unknown revision") || strings.Contains(err.Error(), "bad revision") {
			return nil, nil
		}
		return nil, err
	}
	roots := strings.Fields(string(out))
	slices.Sort(roots)
	return roots, nil
}

// CommitMessages returns full messages of commits in rangeSpec (e.g. "@{u}..HEAD"),
// at most limit of them.
func CommitMessages(ctx context.Context, dir string, limit int, revs ...string) ([]string, error) {
	args := append([]string{"log", "-z", "--format=%B", fmt.Sprintf("--max-count=%d", limit)}, revs...)
	out, err := Run(ctx, dir, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	var msgs []string
	for _, m := range bytes.Split(out, []byte{0}) {
		if s := strings.TrimSpace(string(m)); s != "" {
			msgs = append(msgs, s)
		}
	}
	return msgs, nil
}

// RemoteDefault is the default branch of origin as last fetched: its short
// name and tip, or "" when origin has none that's known.
func RemoteDefault(ctx context.Context, dir string) (name, oid string) {
	cands := []string{"main", "master"}
	if out, err := Run(ctx, dir, "symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil {
		cands = append([]string{strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/remotes/origin/")}, cands...)
	}
	for _, c := range cands {
		if out, err := Run(ctx, dir, "rev-parse", "-q", "--verify", "refs/remotes/origin/"+c+"^{commit}"); err == nil {
			return c, strings.TrimSpace(string(out))
		}
	}
	return "", ""
}

// MergeBase returns the best common ancestor of a and b, "" if they have none.
func MergeBase(ctx context.Context, dir, a, b string) string {
	out, err := Run(ctx, dir, "merge-base", a, b)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// AheadBehind counts commits in a not in b, and in b not in a.
func AheadBehind(ctx context.Context, dir, a, b string) (int, int, error) {
	out, err := Run(ctx, dir, "rev-list", "--left-right", "--count", a+"..."+b, "--")
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("rev-list: unexpected %q", out)
	}
	ahead, _ := strconv.Atoi(f[0])
	behind, _ := strconv.Atoi(f[1])
	return ahead, behind, nil
}
