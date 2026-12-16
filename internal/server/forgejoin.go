package server

import (
	"context"
	"sort"
	"strings"
)

// joinForgeCopies merges repos that are one project hosted on several forges
// (GitHub plus a Gitea copy, say) when no device links them: a checkout with
// both remotes, or a pull mirror's original URL, already would. Evidence, for
// repos on different forge accounts, whatever they're called:
//   - one's default-branch tip is a branch tip on the other (no API calls);
//   - for similar names (transmission-screensaver ~ TransmissionScreensaver),
//     one's default tip is in the other's history: a forge compare,
//     budgeted through j (nil: cached results only);
//   - an empty copy joins the one non-empty repo with a similar name.
//
// Unrelated repos with the same name stay apart.
func (s *Server) joinForgeCopies(ctx context.Context, j *compareJob) {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return
	}
	branches := s.forgeBranches(ctx, ix.repos)
	var frs []*forgeRef
	for _, f := range ix.repos {
		if f.repoID != 0 {
			frs = append(frs, f)
		}
	}
	type join struct {
		a, b           *forgeRef
		reason, detail string
	}
	var joins []join
	for x := 0; x < len(frs); x++ {
		for y := x + 1; y < len(frs); y++ {
			a, b := frs[x], frs[y]
			if a.account == b.account || a.repoID == b.repoID {
				continue
			}
			ba, bb := branches[a.id], branches[b.id]
			ta, tb := defaultTip(a, ba), defaultTip(b, bb)
			if oid := tipOn(ta, bb); oid != "" {
				joins = append(joins, join{a, b, "forge_commits", b.Label() + " has " + a.Label() + "'s default tip " + shortOID(oid)})
				continue
			}
			if oid := tipOn(tb, ba); oid != "" {
				joins = append(joins, join{a, b, "forge_commits", a.Label() + " has " + b.Label() + "'s default tip " + shortOID(oid)})
				continue
			}
			if !similarNames(a.fullName, b.fullName) || (ta == "" && tb == "") {
				continue
			}
			if ta == "" || tb == "" {
				continue // empty copies: below, once every pair is seen
			}
			// Whichever is ahead knows the other's tip.
			for _, p := range [][3]any{{a, tb, ta}, {b, ta, tb}} {
				fx, theirs, mine := p[0].(*forgeRef), p[1].(string), p[2].(string)
				if j != nil {
					j.call(ctx, fx, theirs, mine)
				}
				if r := s.cachedCompare(ctx, fx.id, theirs, mine); r.ok && r.found {
					other := b
					if fx == b {
						other = a
					}
					joins = append(joins, join{a, b, "forge_commits", fx.Label() + " has " + other.Label() + "'s " + shortOID(theirs)})
					break
				}
			}
		}
	}
	// An empty repo can't share commits: join it to the one non-empty repo on
	// another account with a similar name, if there is exactly one.
	for _, e := range frs {
		if len(branches[e.id]) > 0 || e.branchesAt == 0 {
			continue
		}
		var match []*forgeRef
		for _, f := range frs {
			if f.account != e.account && len(branches[f.id]) > 0 && similarNames(e.fullName, f.fullName) {
				match = append(match, f)
			}
		}
		if len(match) == 1 && match[0].repoID != e.repoID {
			joins = append(joins, join{match[0], e, "forge_empty_same_name", e.Label() + " is empty; same name as " + match[0].Label()})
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

// tipOn returns oid if it is a branch tip in bs.
func tipOn(oid string, bs map[string]string) string {
	if oid == "" {
		return ""
	}
	for _, o := range bs {
		if o == oid {
			return oid
		}
	}
	return ""
}

// similarNames compares repo names ignoring owner, case and punctuation:
// transmission-screensaver ~ TransmissionScreensaver.
func similarNames(a, b string) bool {
	norm := func(s string) string {
		var out []rune
		for _, r := range strings.ToLower(nameFromFull(s)) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				out = append(out, r)
			}
		}
		return string(out)
	}
	na := norm(a)
	return na != "" && na == norm(b)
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
