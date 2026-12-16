package server

import (
	"context"
	"sort"
	"strings"
)

// joinForgeCopies merges repos that are one project hosted on several forges
// (GitHub plus a Gitea copy, say) when no device links them: a checkout with
// both remotes, or a pull mirror's original URL, already would. The only
// evidence is commits, never names: two repos on different forge accounts
// join when
//   - one's default-branch tip is a branch tip on the other (no API calls), or
//   - one's default-branch tip is in the other's history: a forge compare,
//     budgeted through j (nil: cached results only) and cached per tip pair.
//     Every pair gets compared in time; similar names only go first.
//
// An empty repo has no commits, so it joins nothing.
func (s *Server) joinForgeCopies(ctx context.Context, j *compareJob) {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return
	}
	branches := s.forgeBranches(ctx, ix.repos)
	var frs []*forgeRef
	for _, f := range ix.repos {
		if f.repoID != 0 && defaultTip(f, branches[f.id]) != "" {
			frs = append(frs, f)
		}
	}
	type join struct {
		a, b           *forgeRef
		reason, detail string
	}
	var joins []join
	type pair struct {
		a, b    *forgeRef
		similar bool
	}
	var toCompare []pair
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
			toCompare = append(toCompare, pair{a, b, similarNames(a.fullName, b.fullName)})
		}
	}
	sort.SliceStable(toCompare, func(i, k int) bool { return toCompare[i].similar && !toCompare[k].similar })
	for _, p := range toCompare {
		a, b := p.a, p.b
		ta, tb := defaultTip(a, branches[a.id]), defaultTip(b, branches[b.id])
		// Whichever is ahead knows the other's tip.
		for _, c := range []struct {
			fx, other    *forgeRef
			theirs, mine string
		}{{a, b, tb, ta}, {b, a, ta, tb}} {
			if j != nil {
				j.call(ctx, c.fx, c.theirs, c.mine)
			}
			if r := s.cachedCompare(ctx, c.fx.id, c.theirs, c.mine); r.ok && r.found {
				joins = append(joins, join{a, b, "forge_commits", c.fx.Label() + " has " + c.other.Label() + "'s " + shortOID(c.theirs)})
				break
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

// similarNames compares repo names ignoring owner, case and punctuation
// (transmission-screensaver ~ TransmissionScreensaver). It only orders which
// pairs get compared first; it is never evidence.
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

// undoNameJoins splits off repos that v0.3.2 joined only because an empty
// copy had the same name as another repo (reason forge_empty_same_name):
// a name is no evidence. Each such forge repo gets its own repo again, with
// its URL identities; the merge row is relabeled so this runs once.
func (s *Server) undoNameJoins(ctx context.Context) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, detail FROM repo_merges WHERE reason = 'forge_empty_same_name'`)
	if err != nil {
		return
	}
	type undo struct {
		id    int64
		label string
	}
	var todo []undo
	for rows.Next() {
		var u undo
		var detail string
		if rows.Scan(&u.id, &detail) == nil {
			u.label, _, _ = strings.Cut(detail, " is empty")
			todo = append(todo, u)
		}
	}
	rows.Close()
	for _, u := range todo {
		if err := s.splitForgeRepo(ctx, u.id, u.label); err != nil {
			s.Log.Warn("undo name join", "merge", u.id, "err", err)
		}
	}
}

func (s *Server) splitForgeRepo(ctx context.Context, mergeID int64, label string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var frID, repoID int64
	var full, norm string
	err = tx.QueryRowContext(ctx, `SELECT fr.id, COALESCE(fr.repo_id, 0), fr.full_name, fr.norm_url FROM forge_repos fr
		JOIN forge_accounts a ON a.id = fr.account_id WHERE a.host || '/' || fr.full_name = ?`, label).Scan(&frID, &repoID, &full, &norm)
	if err == nil && repoID != 0 {
		var others int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forge_repos WHERE repo_id = ? AND id != ?`, repoID, frID).Scan(&others)
		if others > 0 {
			nid, err := createRepo(ctx, tx, nameFromFull(full))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE forge_repos SET repo_id = ? WHERE id = ?`, nid, frID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE repo_identities SET repo_id = ? WHERE kind = 'remote_url' AND repo_id = ?
				AND lower(value) = lower(?)`, nid, repoID, norm); err != nil {
				return err
			}
			s.Log.Info("split off a repo joined by name only", "forge_repo", label)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repo_merges SET reason = 'forge_empty_same_name_undone' WHERE id = ?`, mergeID); err != nil {
		return err
	}
	return tx.Commit()
}
