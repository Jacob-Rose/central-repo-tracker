package server

import (
	"context"
	"sort"
	"strings"
)

// joinForgeCopies merges repos that are one project hosted on several forges
// (GitHub plus a Gitea copy, say) when no device links them: a checkout with
// both remotes, or a pull mirror's original URL, already would. Candidates
// share a repo name; proof is a shared commit: an identical branch tip, or
// one forge's tip in the other's history (a forge compare, budgeted through
// j; nil means cached results only). Same name alone never merges.
func (s *Server) joinForgeCopies(ctx context.Context, j *compareJob) {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return
	}
	branches := s.forgeBranches(ctx, ix.repos)
	groups := map[string][]*forgeRef{}
	for _, f := range ix.repos {
		if f.repoID != 0 {
			k := strings.ToLower(nameFromFull(f.fullName))
			groups[k] = append(groups[k], f)
		}
	}
	type join struct {
		a, b           *forgeRef
		reason, detail string
	}
	var joins []join
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := groups[k]
		for x := 0; x < len(g); x++ {
			for y := x + 1; y < len(g); y++ {
				a, b := g[x], g[y]
				if a.account == b.account || a.repoID == b.repoID {
					continue
				}
				if oid := sharedTip(branches[a.id], branches[b.id]); oid != "" {
					joins = append(joins, join{a, b, "forge_commits", a.Label() + " and " + b.Label() + " both have " + shortOID(oid)})
					continue
				}
				ta, tb := defaultTip(a, branches[a.id]), defaultTip(b, branches[b.id])
				if ta == "" || tb == "" {
					continue // an empty repo proves nothing
				}
				// Whichever is ahead knows the other's tip.
				for _, p := range [][2]*forgeRef{{a, b}, {b, a}} {
					x, other := p[0], p[1]
					mine, theirs := defaultTip(x, branches[x.id]), defaultTip(other, branches[other.id])
					if j != nil {
						j.call(ctx, x, theirs, mine)
					}
					if r := s.cachedCompare(ctx, x.id, theirs, mine); r.ok && r.found {
						joins = append(joins, join{a, b, "forge_commits", x.Label() + " has " + other.Label() + "'s " + shortOID(theirs)})
						break
					}
				}
			}
		}
	}
	if len(joins) == 0 {
		return
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for _, jn := range joins {
		// Earlier joins in this pass may have moved either side already.
		var ra, rb int64
		if tx.QueryRowContext(ctx, `SELECT COALESCE(repo_id, 0) FROM forge_repos WHERE id = ?`, jn.a.id).Scan(&ra) != nil ||
			tx.QueryRowContext(ctx, `SELECT COALESCE(repo_id, 0) FROM forge_repos WHERE id = ?`, jn.b.id).Scan(&rb) != nil ||
			ra == 0 || rb == 0 || ra == rb {
			continue
		}
		if _, err := safeMerge(ctx, tx, min(ra, rb), []mergeCand{{id: max(ra, rb), reason: jn.reason, detail: jn.detail}}); err != nil {
			s.Log.Warn("join forge copies", "err", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		s.Log.Warn("join forge copies", "err", err)
	}
}

// sharedTip is a commit that is a branch tip on both, if any.
func sharedTip(a, b map[string]string) string {
	in := map[string]bool{}
	for _, o := range a {
		in[o] = true
	}
	best := ""
	for _, o := range b {
		if in[o] && (best == "" || o < best) {
			best = o
		}
	}
	return best
}

// defaultTip is the tip of the repo's default branch, else of main or
// master, else of any branch.
func defaultTip(f *forgeRef, bs map[string]string) string {
	for _, n := range []string{f.defaultBranch, "main", "master"} {
		if n != "" && bs[n] != "" {
			return bs[n]
		}
	}
	names := make([]string, 0, len(bs))
	for n := range bs {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 0 {
		return bs[names[0]]
	}
	return ""
}
