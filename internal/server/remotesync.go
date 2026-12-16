package server

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Remote-to-remote sync: are a repo's remotes (GitHub and a Gitea copy, a
// bare repo on a NAS…) holding the same commits? Worked out on the server
// from what it already has: branch tips from connected forges (fresh, and
// authoritative for their repos) and from devices' remote-tracking refs for
// remotes no forge covers. A branch counts when the default branch, which
// every remote should carry, or when at least two remotes have it: a feature
// branch that lives only on GitHub is not a problem.

// SyncRemote is one repository that a repo's remotes point at.
type SyncRemote struct {
	Key    string
	Label  string
	Names  []string // what devices call it, e.g. "origin", "nas"
	Forge  bool     // tips come from the forge's API
	Mirror bool     // a pull mirror: lagging up to Grace is expected
	Grace  time.Duration
	AsOf   int64 // when its tips were read
	heads  map[string]string
	fr     *forgeRef
}

// Name is the shortest way to refer to it: a device's name for it, else its label.
func (r *SyncRemote) Name() string {
	if len(r.Names) > 0 {
		return r.Names[0]
	}
	return r.Label
}

// SyncCell is one remote's tip of one branch, against the branch's lead
// (the tip that contains all the others, when there is one).
type SyncCell struct {
	OID           string
	Unknown       bool // no branch data for this remote
	Missing       bool
	Lead          bool
	Ahead, Behind int  // vs the lead tip
	Counted       bool // out of sync in a way that matters
	Text, Class   string
	Title         string
	Hint          string // command that fixes it, when it's a plain push
}

type SyncBranch struct {
	Name    string
	Default bool
	InSync  bool
	Lead    int // index into RemoteSync.Remotes
	Cells   []SyncCell
}

type RemoteSync struct {
	Remotes      []*SyncRemote
	Branches     []*SyncBranch // the default branch, then out-of-sync ones
	Default      string
	SharedInSync int // other branches on 2+ remotes, all in sync
}

// OutOfSync is the branches whose remotes disagree.
func (rs *RemoteSync) OutOfSync() []*SyncBranch {
	var out []*SyncBranch
	for _, b := range rs.Branches {
		if !b.InSync {
			out = append(out, b)
		}
	}
	return out
}

// devRemote is one device's checkout and its name for a remote.
type devRemote struct {
	c    *Checkout
	name string
}

// relation is "a vs b": commits in a not in b, and in b not in a.
type relation struct{ ahead, behind int }

type syncInput struct {
	ix       *remoteIndex
	repoID   int64
	cos      []*Checkout                        // the repo's checkouts (main ones are used)
	branches map[int64]map[string]string        // forge repo id → branch → oid
	relate   func(a, b string) (relation, bool) // from forge compares; may be nil
}

const maxSyncBranches = 30

func buildRemoteSync(in syncInput) *RemoteSync {
	rs := &RemoteSync{}
	byKey := map[string]*SyncRemote{}
	for _, fr := range in.ix.forgeRepos(in.repoID) {
		if byKey[fr.norm] != nil {
			continue
		}
		r := &SyncRemote{Key: fr.norm, Label: fr.Label(), Mirror: fr.mirror, AsOf: fr.lastSync, fr: fr}
		if fr.branchesAt > 0 {
			r.Forge = true
			r.heads = in.branches[fr.id]
			if r.heads == nil {
				r.heads = map[string]string{}
			}
		}
		if fr.mirror {
			iv := time.Duration(fr.mirrorInterval) * time.Second
			if iv <= 0 {
				iv = 8 * time.Hour // Gitea's default
			}
			r.Grace = iv + time.Hour
		}
		byKey[r.Key] = r
		rs.Remotes = append(rs.Remotes, r)
	}

	// Device-side knowledge: each remote's tips, every remote's name, and how
	// local branches relate to tracking refs (which relates remotes to each
	// other when a local branch sits on one of them).
	rel := map[[2]string]relation{}
	names := map[string][]devRemote{} // remote key → devices that have it
	for _, c := range in.cos {
		if c.Kind == "linked-worktree" || c.Status == "deleted" {
			continue
		}
		heads := map[string]map[string]string{}
		for _, ri := range c.Remotes {
			key := c.remoteKey[ri.Name]
			label := c.remoteLabel[ri.Name]
			if key == "" { // a local path: only means something on that device
				key = "local:" + c.DeviceID + ":" + ri.Name
				label = ri.Name + " on " + c.DeviceName
			}
			r := byKey[key]
			if r == nil {
				r = &SyncRemote{Key: key, Label: label}
				byKey[key] = r
				rs.Remotes = append(rs.Remotes, r)
			}
			if !containsStr(r.Names, ri.Name) {
				r.Names = append(r.Names, ri.Name)
			}
			names[key] = append(names[key], devRemote{c, ri.Name})
			h := ri.Heads
			if h == nil { // older agent: tips only where a local branch matches
				h = map[string]string{}
				for _, b := range c.Refs {
					for _, on := range b.OnRemotes {
						if on.Remote == ri.Name && on.Ahead == 0 && on.Behind == 0 {
							h[b.Name] = b.OID
						}
					}
				}
			}
			heads[ri.Name] = h
			if len(h) == 0 {
				continue // never fetched here: nothing known about its branches
			}
			if !r.Forge && (r.heads == nil || (ri.Heads != nil && ri.UpdatedAt >= r.AsOf)) {
				r.heads, r.AsOf = h, ri.UpdatedAt
			}
		}
		for _, b := range c.Refs {
			for _, on := range b.OnRemotes {
				if tip := heads[on.Remote][b.Name]; tip != "" && tip != b.OID {
					rel[[2]string{b.OID, tip}] = relation{on.Ahead, on.Behind}
				}
			}
		}
	}
	if len(rs.Remotes) < 2 {
		return nil
	}
	for _, r := range rs.Remotes {
		sort.Strings(r.Names)
	}
	relate := func(a, b string) (relation, bool) {
		if a == b {
			return relation{}, true
		}
		if r, ok := rel[[2]string{a, b}]; ok {
			return r, true
		}
		if r, ok := rel[[2]string{b, a}]; ok {
			return relation{r.behind, r.ahead}, true
		}
		if in.relate != nil {
			return in.relate(a, b)
		}
		return relation{}, false
	}

	// The default branch: what the forges say, originals first.
	for _, r := range rs.Remotes {
		if r.fr != nil && r.fr.defaultBranch != "" {
			rs.Default = r.fr.defaultBranch
			break
		}
	}
	if rs.Default == "" {
	pick:
		for _, cand := range []string{"main", "master", "trunk", "develop"} {
			for _, r := range rs.Remotes {
				if r.heads[cand] != "" {
					rs.Default = cand
					break pick
				}
			}
		}
	}

	count := map[string]int{}
	for _, r := range rs.Remotes {
		for b := range r.heads {
			count[b]++
		}
	}
	var others []string
	for b, n := range count {
		if n >= 2 && b != rs.Default {
			others = append(others, b)
		}
	}
	sort.Strings(others)
	if rs.Default != "" && count[rs.Default] > 0 {
		rs.Branches = append(rs.Branches, compareBranch(rs, rs.Default, true, relate, names))
	}
	for _, b := range others {
		sb := compareBranch(rs, b, false, relate, names)
		if sb.InSync {
			rs.SharedInSync++
		} else if len(rs.Branches) < maxSyncBranches {
			rs.Branches = append(rs.Branches, sb)
		}
	}
	return rs
}

func compareBranch(rs *RemoteSync, name string, isDefault bool, relate func(a, b string) (relation, bool),
	names map[string][]devRemote) *SyncBranch {
	sb := &SyncBranch{Name: name, Default: isDefault, InSync: true, Lead: -1}
	tips := make([]string, len(rs.Remotes))
	for i, r := range rs.Remotes {
		if r.heads != nil {
			tips[i] = r.heads[name]
		}
	}
	// Lead: a tip that contains every other tip; else the first remote
	// (forge originals come first) that has the branch.
	for i, t := range tips {
		if t == "" {
			continue
		}
		all := true
		for _, o := range tips {
			if o == "" || o == t {
				continue
			}
			if r, ok := relate(t, o); !ok || r.behind > 0 {
				all = false
				break
			}
		}
		if all {
			sb.Lead = i
			break
		}
	}
	if sb.Lead < 0 {
		for i, t := range tips {
			if t != "" {
				sb.Lead = i
				break
			}
		}
	}
	lead := rs.Remotes[sb.Lead]
	leadTip := tips[sb.Lead]
	for i, r := range rs.Remotes {
		// A remote may carry the default branch under its own name (a NAS
		// copy on master while GitHub moved to main): compare that.
		as, tip := name, tips[i]
		if tip == "" && isDefault && r.heads != nil {
			if alt := altDefault(r, name); alt != "" {
				as, tip = alt, r.heads[alt]
			}
		}
		on := ""
		if as != name {
			on = as + " "
		}
		c := SyncCell{OID: tip}
		switch {
		case r.heads == nil:
			c.Unknown, c.Text, c.Class, c.Title = true, "?", "muted", "no branch data from "+r.Label+" yet: no device has fetched it"
		case tip == "":
			c.Missing, c.Text, c.Class = true, "—", "muted"
			c.Title = name + " is not on " + r.Label
			if isDefault {
				c.Text, c.Class, c.Counted = "missing", "warn", true
				c.Title = "the default branch " + name + " is not on " + r.Label
				c.Hint = pushHint(names, lead, r, name, name, leadTip)
			}
		case i == sb.Lead:
			c.Lead, c.Text, c.Class, c.Title = true, "✓", "clean", "newest: "+shortOID(leadTip)
		case tip == leadTip && as != name:
			c.Text, c.Class = "✓ as "+as, "info"
			c.Title = fmt.Sprintf("has %s's commits, on branch %s", name, as)
		case tip == leadTip:
			c.Text, c.Class, c.Title = "✓", "clean", "same as "+lead.Label
		default:
			c.Counted = true
			rel, ok := relate(leadTip, tip)
			switch {
			case !ok:
				c.Text, c.Class = on+"≠ "+shortOID(tip), "warn"
				c.Title = fmt.Sprintf("%s%s differs from %s (%s); not compared yet", on, shortOID(tip), lead.Label, shortOID(leadTip))
			case rel.behind == 0:
				c.Behind = rel.ahead
				c.Text, c.Class = fmt.Sprintf("%s↓%d", on, rel.ahead), "warn"
				c.Title = fmt.Sprintf("%s%d commit%s behind %s", on, rel.ahead, plural(rel.ahead, "", "s"), lead.Label)
				c.Hint = pushHint(names, lead, r, name, as, leadTip)
				if r.Mirror {
					c.Class = "info"
					c.Title += fmt.Sprintf(" (a mirror: it fetches every %s)", shortDur(r.Grace-time.Hour))
				}
			default:
				c.Behind, c.Ahead = rel.ahead, rel.behind
				c.Text, c.Class = fmt.Sprintf("%s↑%d ↓%d", on, rel.behind, rel.ahead), "alert"
				c.Title = fmt.Sprintf("%sdiverged from %s: %d commit%s only here, %d only there", on, lead.Label,
					rel.behind, plural(rel.behind, "", "s"), rel.ahead)
			}
		}
		if c.Counted {
			sb.InSync = false
		}
		sb.Cells = append(sb.Cells, c)
	}
	return sb
}

// altDefault is the branch a remote holds the default branch as, when it
// lacks it by name: its forge's own default, else main for master or back.
func altDefault(r *SyncRemote, name string) string {
	if r.fr != nil && r.fr.defaultBranch != "" && r.fr.defaultBranch != name && r.heads[r.fr.defaultBranch] != "" {
		return r.fr.defaultBranch
	}
	other := map[string]string{"main": "master", "master": "main"}[name]
	if other != "" && r.heads[other] != "" {
		return other
	}
	return ""
}

// pushHint is the command that brings remote to the lead's tip of branch, if
// a device knows both (or has the lead's commit checked out as branch).
func pushHint(names map[string][]devRemote, lead, target *SyncRemote, branch, as, leadTip string) string {
	dst := ""
	if as != branch {
		dst = ":" + as
	}
	for _, t := range names[target.Key] {
		for _, b := range t.c.Refs {
			if b.Name == branch && b.OID == leadTip {
				return "git push " + t.name + " " + branch + dst
			}
		}
	}
	for _, t := range names[target.Key] {
		for _, l := range names[lead.Key] {
			if l.c == t.c {
				return fmt.Sprintf("git fetch %s && git push %s %s/%s:refs/heads/%s", l.name, t.name, l.name, branch, as)
			}
		}
	}
	return ""
}

// shortDur prints 8h, 1h30m, 45m.
func shortDur(d time.Duration) string {
	out := strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	if strings.HasSuffix(out, "h0m") {
		out = strings.TrimSuffix(out, "0m")
	}
	return out
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// --- server side: data, compares, attention ---

func (s *Server) forgeBranches(ctx context.Context, frs []*forgeRef) map[int64]map[string]string {
	out := map[int64]map[string]string{}
	for _, fr := range frs {
		rows, err := s.DB.QueryContext(ctx, `SELECT name, oid FROM forge_branches WHERE forge_repo_id = ?`, fr.id)
		if err != nil {
			continue
		}
		m := map[string]string{}
		for rows.Next() {
			var n, o string
			if rows.Scan(&n, &o) == nil {
				m[n] = o
			}
		}
		rows.Close()
		out[fr.id] = m
	}
	return out
}

// remoteSync works out remote-to-remote sync for one repo (nil: fewer than
// two remotes).
func (s *Server) remoteSync(ctx context.Context, ix *remoteIndex, repoID int64, cos []*Checkout) *RemoteSync {
	frs := ix.forgeRepos(repoID)
	return buildRemoteSync(syncInput{
		ix: ix, repoID: repoID, cos: cos, branches: s.forgeBranches(ctx, frs),
		relate: func(a, b string) (relation, bool) {
			for _, fr := range frs {
				if r := s.cachedCompare(ctx, fr.id, b, a); r.ok && r.found {
					return relation{r.ahead, r.behind}, true
				}
				if r := s.cachedCompare(ctx, fr.id, a, b); r.ok && r.found {
					return relation{r.behind, r.ahead}, true
				}
			}
			return relation{}, false
		},
	})
}

// repoGroups is every repo that has checkouts or forge repos, with its
// checkouts.
func repoGroups(ix *remoteIndex, cos []*Checkout) map[int64][]*Checkout {
	g := map[int64][]*Checkout{}
	for _, c := range cos {
		if c.RepoID != 0 {
			g[c.RepoID] = append(g[c.RepoID], c)
		}
	}
	for _, f := range ix.repos {
		if f.repoID != 0 {
			if _, ok := g[f.repoID]; !ok {
				g[f.repoID] = nil
			}
		}
	}
	return g
}

// compareRemotes asks the forges how remotes that disagree relate.
func (s *Server) compareRemotes(ctx context.Context, ix *remoteIndex, cos []*Checkout, j *compareJob) {
	for repoID, rc := range repoGroups(ix, cos) {
		if len(ix.forgeRepos(repoID)) == 0 {
			continue
		}
		rs := s.remoteSync(ctx, ix, repoID, rc)
		if rs == nil {
			continue
		}
		for _, b := range rs.OutOfSync() {
			lead := rs.Remotes[b.Lead]
			leadTip := b.Cells[b.Lead].OID
			for i, c := range b.Cells {
				if !strings.HasPrefix(c.Text, "≠") {
					continue
				}
				if lead.fr != nil {
					j.call(ctx, lead.fr, c.OID, leadTip)
				}
				if r := rs.Remotes[i]; r.fr != nil {
					j.call(ctx, r.fr, leadTip, c.OID)
				}
			}
		}
	}
}

// remoteRules raises remotes_diverged for branches whose remotes have
// disagreed for longer than the grace period (a mirror's own interval when
// only mirrors lag).
func (s *Server) remoteRules(ctx context.Context, cos []*Checkout, repoNames map[int64]string, now time.Time) []Item {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return nil
	}
	grace := time.Duration(s.settingInt(ctx, "remote_sync_hours")) * time.Hour
	var live []*Checkout
	for _, c := range cos {
		if c.Status != "deleted" {
			live = append(live, c)
		}
	}
	type div struct {
		fp    string
		since int64
	}
	known := map[string]div{}
	rows, err := s.DB.QueryContext(ctx, `SELECT repo_id, branch, fingerprint, since FROM remote_divergence`)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var id int64
		var b string
		var d div
		if rows.Scan(&id, &b, &d.fp, &d.since) == nil {
			known[strconv.FormatInt(id, 10)+"\x00"+b] = d
		}
	}
	rows.Close()

	var items []Item
	seen := map[string]bool{}
	for repoID, rc := range repoGroups(ix, live) {
		rs := s.remoteSync(ctx, ix, repoID, rc)
		if rs == nil {
			continue
		}
		for _, b := range rs.OutOfSync() {
			lead := rs.Remotes[b.Lead]
			var lagging, parts []string
			var hints []string
			onlyMirrors := true
			wait := grace
			sev := "info"
			if b.Default {
				sev = "warn"
			}
			for i, c := range b.Cells {
				if !c.Counted {
					continue
				}
				r := rs.Remotes[i]
				lagging = append(lagging, r.Key)
				what := ""
				switch {
				case c.Missing:
					what = "doesn't have it (" + lead.Name() + " does)"
				case c.Ahead > 0:
					what = fmt.Sprintf("has diverged from %s (%d commits only there, %d only on %s)", lead.Name(), c.Ahead, c.Behind, lead.Name())
					sev = "warn"
				case c.Behind > 0:
					what = fmt.Sprintf("is %d commit%s behind %s", c.Behind, plural(c.Behind, "", "s"), lead.Name())
				default:
					what = "differs from " + lead.Name()
				}
				parts = append(parts, r.Name()+" "+what)
				if c.Hint != "" {
					hints = append(hints, c.Hint)
				}
				if r.Mirror && c.Ahead == 0 && !c.Missing {
					wait = max(wait, r.Grace)
				} else {
					onlyMirrors = false
				}
			}
			if !onlyMirrors {
				wait = grace
			}
			sort.Strings(lagging)
			fp := strings.Join(lagging, ",")
			k := strconv.FormatInt(repoID, 10) + "\x00" + b.Name
			seen[k] = true
			d, ok := known[k]
			if !ok || d.fp != fp {
				d = div{fp, now.Unix()}
				_, _ = s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO remote_divergence (repo_id, branch, fingerprint, since) VALUES (?, ?, ?, ?)`,
					repoID, b.Name, fp, d.since)
			}
			if now.Sub(time.Unix(d.since, 0)) < wait {
				continue
			}
			items = append(items, Item{
				Rule: "remotes_diverged", Subject: "repo:" + strconv.FormatInt(repoID, 10) + ":" + b.Name, RepoID: repoID, Severity: sev,
				Title:       fmt.Sprintf("%s %s: %s", repoNames[repoID], b.Name, strings.Join(parts, "; ")),
				Detail:      fmt.Sprintf("Out of sync for %s. Tips: %s.", Age(d.since), tipList(rs, b)),
				Hint:        strings.Join(hints, " && "),
				Fingerprint: fp,
			})
		}
	}
	for k := range known {
		if !seen[k] {
			id, b, _ := strings.Cut(k, "\x00")
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM remote_divergence WHERE repo_id = ? AND branch = ?`, id, b)
		}
	}
	return items
}

func tipList(rs *RemoteSync, b *SyncBranch) string {
	var p []string
	for i, c := range b.Cells {
		if c.OID != "" {
			p = append(p, rs.Remotes[i].Label+" "+shortOID(c.OID))
		}
	}
	return strings.Join(p, ", ")
}
