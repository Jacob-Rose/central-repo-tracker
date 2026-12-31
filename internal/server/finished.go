package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

const (
	// A worktree whose pull request was merged is finished once it has been
	// quiet this long: before, someone may still be at work in it.
	finishedQuiet = agentActiveFor
	// One that is only pushed is, when nobody has touched it for this long.
	finishedIdle = 7 * 24 * time.Hour
)

const ruleFinished = "worktrees_finished"

// markMerged sets MergedPR on the linked worktrees whose current commit is the
// tip a pull request was merged at. It uses only merges their owner can see.
func (s *Server) markMerged(ctx context.Context, cos []*Checkout) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT fr.repo_id, m.head_oid, m.number, COALESCE(a.user_id, 0) FROM forge_merges m
		JOIN forge_repos fr ON fr.id = m.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.repo_id IS NOT NULL AND m.head_oid != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type tip struct {
		repo int64
		oid  string
		user int64 // 0: everyone's forge account
	}
	prs := map[tip]int{}
	for rows.Next() {
		var t tip
		var n int
		if err := rows.Scan(&t.repo, &t.oid, &n, &t.user); err != nil {
			return err
		}
		prs[t] = n
	}
	for _, c := range cos {
		if c.Kind != string(proto.KindLinkedWorktree) || c.Other {
			continue
		}
		for _, u := range []int64{c.UserID, 0} {
			if n := prs[tip{c.RepoID, c.Snap.Head.OID, u}]; n != 0 {
				c.MergedPR = n
			}
		}
	}
	return rows.Err()
}

// finished says why a linked worktree looks done with and holds nothing that
// isn't pushed or merged: "#12 merged", "untouched for 9d". "" when it isn't.
// Call markMerged first.
func (c *Checkout) finished(now time.Time) string {
	s := &c.Snap
	if c.Kind != string(proto.KindLinkedWorktree) || c.Status != "live" || c.Other ||
		s.Counts.Dirty() || s.Op != "" || s.Error != "" ||
		s.Worktree != nil && (s.Worktree.Locked || s.Worktree.Missing) {
		return ""
	}
	last := c.LastAct
	if last == 0 {
		last = c.ObservedAt
	}
	quiet := now.Sub(time.Unix(last, 0))
	switch {
	case c.MergedPR != 0 && quiet >= finishedQuiet:
		return fmt.Sprintf("#%d merged", c.MergedPR)
	case s.Upstream != nil && !s.Upstream.Gone && s.Upstream.Ahead == 0 && quiet >= finishedIdle:
		return "pushed, untouched for " + gap(int64(quiet/time.Second))
	}
	return ""
}

// finishedRules makes one item per device of its finished worktrees: they are
// housekeeping, not something to act on one by one.
func (rc *ruleCtx) finishedRules(cos []*Checkout) []Item {
	type worktree struct {
		c   *Checkout
		why string
	}
	byDev := map[string][]worktree{}
	mains := map[string]string{} // device/key → path
	for _, c := range cos {
		mains[c.DeviceID+"/"+c.Key] = c.Path
		if why := c.finished(rc.now); why != "" {
			byDev[c.DeviceID] = append(byDev[c.DeviceID], worktree{c, why}) // the device its path is from
		}
	}
	var out []Item
	for id, wts := range byDev {
		slices.SortFunc(wts, func(a, b worktree) int {
			if n := strings.Compare(rc.repoNames[a.c.RepoID], rc.repoNames[b.c.RepoID]); n != 0 {
				return n
			}
			return strings.Compare(a.c.Name, b.c.Name)
		})
		var detail, hint, ids []string
		for _, w := range wts {
			branch := w.c.Snap.Head.Branch
			if branch == "" {
				branch = w.c.Name
			}
			detail = append(detail, fmt.Sprintf("%s: %s (%s)", rc.repoNames[w.c.RepoID], branch, w.why))
			if cmd := removeCommand(mains[w.c.DeviceID+"/"+w.c.ParentKey], w.c.Path); cmd != "" {
				hint = append(hint, cmd)
			}
			ids = append(ids, itoa(w.c.subjectID()))
		}
		detail = append(detail, "Nothing here is unpushed. Removing a worktree also deletes its git-ignored files, such as a local .env.")
		slices.Sort(ids)
		out = append(out, Item{
			Rule: ruleFinished, Subject: "device:" + id, Severity: "info",
			Title:       fmt.Sprintf("%d finished worktree%s on %s", len(wts), plural(len(wts), "", "s"), rc.devices[id].Name),
			Detail:      strings.Join(detail, "\n"),
			Hint:        strings.Join(hint, "\n"),
			Fingerprint: strings.Join(ids, ","),
			UserID:      rc.devices[id].UserID,
		})
	}
	return out
}

// removeCommand removes a worktree, from its main checkout when that is known.
// "" when the device doesn't send paths.
func removeCommand(main, wt string) string {
	if !strings.ContainsAny(wt, `/\`) {
		return ""
	}
	if !strings.ContainsAny(main, `/\`) {
		return "git worktree remove " + quotePath(wt)
	}
	return "git -C " + quotePath(main) + " worktree remove " + quotePath(wt)
}

// quotePath quotes a path for a shell if it has to be, leaving a leading ~
// outside the quotes, where it still means the home directory.
func quotePath(p string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`/\._-~:+@,`, r) || r > 127
	}
	if !strings.ContainsFunc(p, func(r rune) bool { return !plain(r) }) {
		return p
	}
	home := ""
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, p = p[:2], p[2:]
	}
	return home + "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// resurfaces reports whether a dismissed item comes back, given its
// fingerprint when it was last seen. Finished worktrees only do when there is
// a new one: removing some is no news.
func (it Item) resurfaces(was string) bool {
	if it.Rule != ruleFinished {
		return was != it.Fingerprint
	}
	old := strings.Split(was, ",")
	return slices.ContainsFunc(strings.Split(it.Fingerprint, ","), func(id string) bool { return !slices.Contains(old, id) })
}
