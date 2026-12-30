package server

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
)

// Compare each checkout's current branch with every connected forge that
// hosts one of its remotes, not only the one it tracks: work pushed to GitHub
// but not to the Gitea copy shows up too.

// remoteTarget is one remote of a checkout that a connected forge covers,
// with the device's own view of it (its remote-tracking ref).
type remoteTarget struct {
	remote  string // the device's name for it
	fr      *forgeRef
	branch  string
	tip     string // remote-tracking ref of branch, as of the last fetch/push
	ahead   int    // local vs tip
	behind  int
	tracked bool // tip, ahead and behind are known
}

func forgeTargets(ix *remoteIndex, c *Checkout) []remoteTarget {
	s := &c.Snap
	if ix == nil || s.Head.OID == "" || s.Head.Detached || s.Head.Branch == "" {
		return nil
	}
	var out []remoteTarget
	seen := map[int64]bool{}
	for _, r := range s.RepoHints.Remotes {
		_, fr := ix.Resolve(r.URL)
		if fr == nil || seen[fr.id] {
			continue
		}
		seen[fr.id] = true
		t := remoteTarget{remote: r.Name, fr: fr, branch: s.Head.Branch}
		if u := s.Upstream; u != nil && u.Remote == r.Name {
			t.branch = u.Branch
			t.tip, t.ahead, t.behind, t.tracked = u.OID, u.Ahead, u.Behind, true
		} else {
			t.tip, t.ahead, t.behind, t.tracked = trackingOf(c, r.Name, t.branch)
		}
		out = append(out, t)
	}
	up := ""
	if s.Upstream != nil {
		up = s.Upstream.Remote
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].remote == up && out[j].remote != up })
	return out
}

// trackingOf is the device's remote-tracking ref for branch on remote, and
// HEAD's position against it (main checkouts only: they carry the refs).
func trackingOf(c *Checkout, remote, branch string) (tip string, ahead, behind int, ok bool) {
	for _, ri := range c.Remotes {
		if ri.Name == remote {
			tip = ri.Heads[branch]
		}
	}
	for _, b := range c.Refs {
		if b.Name != branch || b.OID != c.Snap.Head.OID {
			continue
		}
		for _, on := range b.OnRemotes {
			if on.Remote == remote {
				if tip == "" && on.Ahead == 0 && on.Behind == 0 {
					tip = b.OID
				}
				return tip, on.Ahead, on.Behind, tip != ""
			}
		}
	}
	return tip, 0, 0, false
}

func (s *Server) branchOID(ctx context.Context, frID int64, name string) (string, bool) {
	var oid string
	err := s.DB.QueryRowContext(ctx, `SELECT oid FROM forge_branches WHERE forge_repo_id = ? AND name = ?`, frID, name).Scan(&oid)
	return oid, err == nil
}

type cmpResult struct {
	ahead, behind int
	found         bool
	ok            bool // cached
}

func (s *Server) cachedCompare(ctx context.Context, frID int64, base, head string) cmpResult {
	var r cmpResult
	var found int
	err := s.DB.QueryRowContext(ctx, `SELECT ahead, behind, found FROM compare_cache WHERE forge_repo_id = ? AND base = ? AND head = ?`,
		frID, base, head).Scan(&r.ahead, &r.behind, &found)
	r.found, r.ok = found == 1, err == nil
	return r
}

// attachForge resolves every checkout's remotes to repositories and fills
// Checkout.Forge from cached forge data (no API calls).
func (s *Server) attachForge(ctx context.Context, cos []*Checkout) error {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return err
	}
	for _, c := range cos {
		c.resolveRemotes(ix)
	}
	if len(ix.repos) == 0 {
		return nil
	}
	for _, c := range cos {
		for _, t := range forgeTargets(ix, c) {
			c.Forge = append(c.Forge, s.forgeCompare(ctx, c, t))
		}
	}
	return nil
}

func (s *Server) forgeCompare(ctx context.Context, c *Checkout, t remoteTarget) *ForgeCompare {
	fc := &ForgeCompare{Remote: t.remote, Forge: t.fr.Label(), Branch: t.branch, Known: true}
	f, ok := s.branchOID(ctx, t.fr.id, t.branch)
	if !ok {
		fc.Missing = true
		return fc
	}
	fc.OID = f
	local := c.Snap.Head.OID
	if local == f {
		fc.InSync = true
		return fc
	}
	r := s.cachedCompare(ctx, t.fr.id, f, local)
	switch {
	case !r.ok:
		fc.Known = false // compare job hasn't run yet
	case r.found:
		fc.LocalAhead, fc.LocalBehind = r.ahead, r.behind
	case !t.tracked:
		fc.Known = false // not on the forge, and no tracking ref to go by
	default:
		// The local commit isn't on the forge: it's ahead by its unpushed
		// commits; behind by what the forge gained since the last fetch.
		fc.LocalAhead = t.ahead
		if t.tip != "" && t.tip != f {
			if r2 := s.cachedCompare(ctx, t.fr.id, t.tip, f); r2.ok && r2.found {
				fc.LocalBehind = r2.ahead + t.behind
			}
		} else {
			fc.LocalBehind = t.behind
		}
	}
	return fc
}

// compareJob runs forge Compare calls into compare_cache, bounded per run to
// stay gentle on API rate limits.
type compareJob struct {
	s       *Server
	clients map[int64]forge.Forge
	budget  int
}

func (j *compareJob) call(ctx context.Context, fr *forgeRef, base, head string) {
	if j.budget <= 0 || base == "" || head == "" || base == head || fr.kind == "git" {
		return
	}
	s := j.s
	if r := s.cachedCompare(ctx, fr.id, base, head); r.ok {
		return
	}
	cl, ok := j.clients[fr.account]
	if !ok {
		var err error
		cl, _, err = s.forgeClient(ctx, fr.account)
		if err != nil {
			j.clients[fr.account] = nil
			return
		}
		j.clients[fr.account] = cl
	}
	if cl == nil {
		return
	}
	j.budget--
	cmp, err := cl.Compare(ctx, fr.fullName, base, head)
	found := 1
	if errors.Is(err, forge.ErrNotFound) {
		found = 0
	} else if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("compare", "repo", fr.fullName, "err", err)
		}
		return
	}
	_, _ = s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO compare_cache (forge_repo_id, base, head, ahead, behind, found, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, fr.id, base, head, cmp.Ahead, cmp.Behind, found, time.Now().Unix())
}

// runCompares fills compare_cache for checkouts whose branch differs from a
// forge, then for remotes of one repo that disagree with each other.
func (s *Server) runCompares(ctx context.Context) {
	if s.Offline {
		s.joinForgeCopies(ctx, nil) // from cached data only
		return                      // compare_cache stays as it is; pages still read it
	}
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil || len(ix.repos) == 0 {
		return
	}
	cos, err := s.loadCheckouts(ctx, 0, false)
	if err != nil {
		return
	}
	const maxBudget = 30
	j := &compareJob{s: s, clients: map[int64]forge.Forge{}, budget: maxBudget}
	done := s.jobs.start("compare")
	defer func() {
		done(nil, time.Time{})
		s.jobs.setBudget("compare", maxBudget-j.budget)
	}()
	for _, c := range cos {
		if ctx.Err() != nil {
			return
		}
		for _, t := range forgeTargets(ix, c) {
			f, ok := s.branchOID(ctx, t.fr.id, t.branch)
			if !ok || f == c.Snap.Head.OID {
				continue
			}
			j.call(ctx, t.fr, f, c.Snap.Head.OID)
			if r := s.cachedCompare(ctx, t.fr.id, f, c.Snap.Head.OID); r.ok && !r.found {
				j.call(ctx, t.fr, t.tip, f)
			}
		}
	}
	s.compareRemotes(ctx, ix, cos, j)
	// Its own budget: comparing every pair of repos across forges takes a
	// while the first time, and mustn't starve the checkout compares.
	s.joinForgeCopies(ctx, &compareJob{s: s, clients: j.clients, budget: 40})
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM compare_cache WHERE fetched_at < ?`, time.Now().Add(-30*24*time.Hour).Unix())
}
