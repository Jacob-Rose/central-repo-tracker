package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The People section of a repo page: everyone working on it, on which
// device and branch, and where each branch left the default one. sharedCopies
// is the one place a member's pages get anything about other people's copies
// from (the dashboard uses it too), so it passes on only what may be shown: names, branches and counts, never paths, files
// or commit messages.

type People struct {
	Groups   []PersonGroup
	Branches []PlayBranch
	Filter   string // "" | work | active
	Hidden   int    // copies the filter leaves out
}

type PersonGroup struct {
	Name string
	You  bool
	Rows []PersonRow
}

type PersonRow struct {
	Device, Name, Branch, Agent string
	SharedWith                  []Sharer // its owner's other devices with the same folder
	Worktree, Detached, Stale   bool
	Hidden                      string // why other members don't see it ("": they do)
	Head                        string
	Base                        *proto.BranchBase
	Badges                      []Badge
	LastAct                     int64

	uid       int64
	unique    bool                 // has work that exists only there
	onRemotes []proto.BranchRemote // that have the current branch
	hasRemote bool
}

// PlayBranch is a branch someone has checked out or hasn't pushed.
type PlayBranch struct {
	Name    string
	Who     []string // "alice (laptop)"
	Differs bool     // different people have it at different commits
}

// branchHolder is one copy that has a branch.
type branchHolder struct {
	uid      int64
	who, oid string
}

// copyRow is a copy as it was read, to make a PersonRow from.
type copyRow struct {
	PersonRow
	repoID, lastSeen, dirtySince int64
	username, person             string
	device, key, parent, status  string
	snap                         proto.Snapshot
	refs                         []proto.Branch
	remotes                      []proto.RemoteInfo
	main                         *copyRow // holds its refs; itself unless a worktree
	aliases                      []string // device/key of the rows mergeSharedRows left out
}

// mergeSharedRows is mergeShared for copyRows. at has what decides between
// the rows of a copy on a shared drive.
func mergeSharedRows(all []*copyRow, at map[*copyRow]*Checkout) []*copyRow {
	groups := map[sharedID][]*copyRow{}
	for _, c := range all {
		if k := at[c].SharedKey; k != "" {
			groups[sharedID{c.uid, k}] = append(groups[sharedID{c.uid, k}], c)
		}
	}
	return slices.DeleteFunc(all, func(c *copyRow) bool {
		if g := groups[sharedID{c.uid, at[c].SharedKey}]; len(g) > 1 {
			rows := make([]*Checkout, len(g))
			for i, o := range g {
				rows[i] = at[o]
			}
			if currentCopy(rows) != at[c] {
				return true
			}
			at[c].takeRefs(rows)
			c.refs, c.remotes = at[c].Refs, at[c].Remotes
			for _, o := range g {
				if o == c {
					continue
				}
				c.aliases = append(c.aliases, o.device+"/"+o.key)
				if o.status == "deleted" {
					continue
				}
				c.SharedWith = append(c.SharedWith, Sharer{DeviceID: o.device, Name: o.Device, Last: o.lastSeen})
				if o.status == "live" && c.status == "live" {
					c.LastAct = max(c.LastAct, o.LastAct)
				}
			}
		}
		return c.status == "deleted"
	})
}

// sharedSQL is whether a copy is shown to other members, given repos rp and
// its owner's repo_sharing sh.
const sharedSQL = `COALESCE(sh.share, rp.org) = 1 AND d.private = 0`

// seesShared reports whether the viewer's pages add others' shared copies to
// their own: a member in the organization view. (Everyone's copies are among
// an admin's own there.)
func (u *User) seesShared() bool {
	return u != nil && u.Team && !u.Personal && !u.Can(PermEveryone)
}

// checkout is someone else's copy as a Checkout, for the commit graph and the
// agents list, with only what may be shown: no path, file names, error text
// or remote names and URLs. Remote branch tips stay, to tell what is pushed.
func (c *copyRow) checkout() *Checkout {
	sn := &c.snap
	out := &Checkout{Other: true, DeviceID: c.device, DeviceName: c.username + "/" + c.Device, UserID: c.uid, DeviceLast: c.lastSeen,
		Key: c.key, RepoID: c.repoID, Kind: string(sn.Kind), ParentKey: c.parent, Name: c.Name, Branch: c.Branch, Status: c.status,
		SharedWith: c.SharedWith, aliases: c.aliases,
		LastAct: c.LastAct, AgentTool: c.Agent, DirtySince: c.dirtySince, ObservedAt: sn.ObservedAt,
		Snap: proto.Snapshot{Kind: sn.Kind, Head: sn.Head, Counts: sn.Counts, Stash: sn.Stash}}
	if sn.Agent != nil {
		out.Snap.Agent = &proto.Agent{Tool: sn.Agent.Tool}
	}
	if sn.Upstream != nil {
		out.Snap.Upstream = &proto.Upstream{Ahead: sn.Upstream.Ahead, Behind: sn.Upstream.Behind}
	}
	for _, b := range c.refs {
		out.Refs = append(out.Refs, proto.Branch{Name: b.Name, OID: b.OID})
	}
	for _, r := range c.remotes {
		out.Remotes = append(out.Remotes, proto.RemoteInfo{Heads: r.Heads})
	}
	return out
}

// withShared adds others' shared copies to the viewer's own checkouts when
// their view has them. repoID 0: of every repo.
func (s *Server) withShared(ctx context.Context, repoID int64, cos []*Checkout) ([]*Checkout, error) {
	me := viewer(ctx)
	if !me.seesShared() {
		return cos, nil
	}
	shared, err := s.sharedCopies(ctx, repoID)
	if err != nil {
		return nil, err
	}
	for _, c := range shared {
		if c.uid != me.ID {
			co := c.checkout()
			co.shared = &c.PersonRow
			cos = append(cos, co)
		}
	}
	return cos, nil
}

// sharedCopies are the copies whose state the viewer may see: their own, and
// those others share (all of them for admins). repoID 0: of every repo.
func (s *Server) sharedCopies(ctx context.Context, repoID int64) ([]*copyRow, error) {
	me := viewer(ctx)
	q := `SELECT c.repo_id, u.id, u.username, u.display_name, d.id, d.name, d.last_seen, c.key, c.parent_key, c.name, c.kind, c.branch,
			c.status, c.last_activity, c.agent_tool, c.state, COALESCE(r.branches, ''), COALESCE(r.remotes, ''), COALESCE(r.observed_at, 0),
			c.dirty_since, d.private, COALESCE(sh.share, rp.org), c.shared_key, c.gone, c.observed_at, c.updated_at
		FROM checkouts c JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		JOIN users u ON u.id = d.user_id
		JOIN repos rp ON rp.id = c.repo_id
		LEFT JOIN repo_sharing sh ON sh.repo_id = c.repo_id AND sh.user_id = u.id
		LEFT JOIN repo_refs r ON r.device_id = c.device_id AND r.checkout_key = c.key
		WHERE ? IN (0, c.repo_id) AND (c.status != 'deleted' OR c.shared_key != '')`
	args := []any{repoID}
	if !me.Can(PermEveryone) {
		q += ` AND (u.id = ? OR (` + sharedSQL + `))`
		args = append(args, me.ID)
		if repoID == 0 {
			// A copy of a personal repo the viewer doesn't have isn't theirs
			// to know of, shared or not.
			q += ` AND (rp.org = 1 OR ` + repoVisibleSQL("c.repo_id") + `)`
			args = append(args, me.ID, me.ID)
		}
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY u.id != ?, u.username, d.name, c.name, c.id`, append(args, me.ID)...)
	if err != nil {
		return nil, err
	}
	var all []*copyRow
	at := map[*copyRow]*Checkout{}
	byKey := map[string]*copyRow{} // main checkouts hold their worktrees' refs
	for rows.Next() {
		c, co := &copyRow{}, &Checkout{}
		var display, kind, state, refs, remotes string
		var private, share bool
		if err := rows.Scan(&c.repoID, &c.uid, &c.username, &display, &c.device, &c.Device, &c.lastSeen, &c.key, &c.parent, &c.Name, &kind, &c.Branch,
			&c.status, &c.LastAct, &c.Agent, &state, &refs, &remotes, &co.RefsAt,
			&c.dirtySince, &private, &share, &co.SharedKey, &co.Gone, &co.ObservedAt, &co.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		c.person = (&User{Username: c.username, DisplayName: display}).Label()
		c.Worktree = kind == string(proto.KindLinkedWorktree)
		switch {
		case !share:
			c.Hidden = "not shared"
		case private:
			c.Hidden = "private device"
		}
		_ = json.Unmarshal([]byte(state), &c.snap)
		if refs != "" {
			_ = json.Unmarshal([]byte(refs), &c.refs)
		}
		if remotes != "" {
			_ = json.Unmarshal([]byte(remotes), &c.remotes)
		}
		co.Status, co.Snap, co.DeviceID, co.refsFrom = c.status, c.snap, c.device, c.device
		co.Refs, co.Remotes = c.refs, c.remotes
		at[c] = co
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	all = mergeSharedRows(all, at)
	for _, c := range all {
		byKey[c.device+"/"+c.key] = c
		for _, a := range c.aliases {
			byKey[a] = c // another device's worktree of a shared copy
		}
		c.Stale = (&Checkout{DeviceLast: c.lastSeen, SharedWith: c.SharedWith}).DeviceStale()
	}
	// Branches checked out somewhere have a row of their own.
	type branchOf struct {
		main   *copyRow
		branch string
	}
	checkedOut := map[branchOf]bool{}
	for _, c := range all {
		c.main = c
		if c.Worktree {
			if m := byKey[c.device+"/"+c.parent]; m != nil {
				c.main = m
			}
		}
		checkedOut[branchOf{c.main, c.Branch}] = true
		at[c].readRepo(at[c.main])
		c.snap, c.Base, c.onRemotes, c.hasRemote = at[c].Snap, at[c].Base, at[c].OnRemotes, at[c].hasRemote
	}

	for _, c := range all {
		sn := &c.snap
		c.Detached = sn.Head.Detached
		c.Head = shortOID(sn.Head.OID)
		var elsewhere []string
		for _, b := range c.refs {
			if !checkedOut[branchOf{c, b.Name}] && unpushed(b, c.hasRemote) {
				elsewhere = append(elsewhere, b.Name)
			}
		}
		c.badges(sn, c.status, c.dirtySince, elsewhere)
	}
	return all, nil
}

// repoPeople is nil when nobody else's copies are visible to the viewer.
func (s *Server) repoPeople(ctx context.Context, repoID int64, filter string) (*People, error) {
	me := viewer(ctx)
	all, err := s.sharedCopies(ctx, repoID)
	if err != nil || !slices.ContainsFunc(all, func(c *copyRow) bool { return c.uid != me.ID }) {
		return nil, err
	}

	// The default branch's tip on the forges the viewer can see, to say when
	// a copy hasn't fetched it.
	forgeTip, forgeDefault := map[string]bool{}, ""
	if ix, err := loadRemoteIndex(ctx, s.DB); err == nil {
		frs := ix.forgeRepos(repoID)
		for id, bs := range s.forgeBranches(ctx, frs) {
			for _, fr := range frs {
				if fr.id == id && bs[fr.defaultBranch] != "" {
					forgeTip[bs[fr.defaultBranch]] = true
				}
			}
		}
		if len(frs) > 0 {
			forgeDefault = frs[0].defaultBranch
		}
	}

	p := &People{}
	if filter == "work" || filter == "active" {
		p.Filter = filter
	}
	holders := map[string][]branchHolder{}
	inPlay := map[string]bool{}
	recent := time.Now().Add(-7 * 24 * time.Hour).Unix()
	for _, c := range all {
		if !c.Detached && c.Branch != "" {
			inPlay[c.Branch] = true
		}
		who := c.person + " (" + c.Device + ")"
		for _, b := range c.refs {
			holders[b.Name] = append(holders[b.Name], branchHolder{c.uid, who, b.OID})
			if b.Upstream == "" || b.UpstreamGone || b.Ahead > 0 {
				inPlay[b.Name] = true
			}
		}
		// Its view of the default branch is behind the forge's.
		if forgeDefault != "" && len(forgeTip) > 0 {
			known, current := false, false
			for _, rm := range c.main.remotes {
				if tip := rm.Heads[forgeDefault]; tip != "" {
					known = true
					current = current || forgeTip[tip]
				}
			}
			if known && !current {
				c.Badges = append(c.Badges, Badge{Text: "older " + forgeDefault, Class: "info",
					Title: "hasn't fetched the newest " + forgeDefault + ", so \"behind\" may be more than shown"})
			}
		}
		if p.Filter == "work" && !c.unique || p.Filter == "active" && c.LastAct < recent {
			p.Hidden++
			continue
		}
		if n := len(p.Groups); n == 0 || p.Groups[n-1].Rows[0].uid != c.uid {
			p.Groups = append(p.Groups, PersonGroup{Name: c.person, You: c.uid == me.ID})
		}
		g := &p.Groups[len(p.Groups)-1]
		g.Rows = append(g.Rows, c.PersonRow)
	}
	for name := range inPlay {
		b := PlayBranch{Name: name}
		tips := map[int64]map[string]bool{} // person → commits they have it at
		for _, h := range holders[name] {
			b.Who = append(b.Who, h.who)
			if tips[h.uid] == nil {
				tips[h.uid] = map[string]bool{}
			}
			tips[h.uid][h.oid] = true
		}
		if len(b.Who) == 0 {
			continue
		}
		b.Differs = differ(tips)
		p.Branches = append(p.Branches, b)
	}
	slices.SortFunc(p.Branches, func(a, b PlayBranch) int {
		if a.Differs != b.Differs {
			return b2i(b.Differs) - b2i(a.Differs)
		}
		if c := cmp.Compare(len(b.Who), len(a.Who)); c != 0 {
			return c
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return p, nil
}

// differ reports whether some two people have no commit in common.
func differ(tips map[int64]map[string]bool) bool {
	for a, at := range tips {
		for b, bt := range tips {
			if a >= b {
				continue
			}
			shared := false
			for oid := range at {
				shared = shared || bt[oid]
			}
			if !shared {
				return true
			}
		}
	}
	return false
}

// unpushed reports whether a branch has commits no remote is known to have.
func unpushed(b proto.Branch, hasRemote bool) bool {
	if b.Upstream != "" && !b.UpstreamGone {
		return b.Ahead > 0
	}
	return hasRemote && (b.Base == nil || b.Base.Ahead > 0) && !slices.ContainsFunc(b.OnRemotes, func(r proto.BranchRemote) bool { return r.Ahead == 0 })
}

// Severity is that of its worst badge.
func (p *PersonRow) Severity() Severity {
	sev := SevClean
	for _, b := range p.Badges {
		switch b.Class {
		case "alert":
			sev = max(sev, SevAlert)
		case "warn":
			sev = max(sev, SevWarn)
		case "info":
			sev = max(sev, SevInfo)
		}
	}
	return sev
}

// badges says what state the copy is in, worst first: everything its owner's
// own card says (Checkout.Badges) that concerns the others, in counts and
// branch names. elsewhere are its branches with unpushed commits that aren't
// checked out.
func (p *PersonRow) badges(s *proto.Snapshot, status string, dirtySince int64, elsewhere []string) {
	add := func(class, text, title string) {
		p.Badges = append(p.Badges, Badge{Text: text, Class: class, Title: title})
	}
	if status == "offline" {
		add("muted", "offline", "its drive is not plugged in")
	}
	if s.Error != "" { // git's words can hold a path
		add("alert", "⚠ error", "the agent couldn't read this copy; what's shown is the last known state")
	}
	if s.Worktree != nil && s.Worktree.Missing {
		add("alert", "⌀ dir missing", "worktree directory is gone")
	}
	if s.Op != "" {
		title := s.Op + " in progress"
		if s.OpBranch != "" {
			title += " on " + s.OpBranch
		}
		add("alert", "⚠ "+s.Op, title)
	}
	if n := s.Counts.Conflicted; n > 0 {
		add("alert", fmt.Sprintf("%d conflicted", n), "")
		p.unique = true
	}
	if d := dirtyText(s.Counts); d != "" {
		class, text, title := "warn", "● "+d, "uncommitted"
		if dirtySince > 0 {
			at := time.Unix(dirtySince, 0)
			if time.Since(at) > 72*time.Hour {
				class = "alert"
			}
			text += " · " + Age(dirtySince)
			title += " since " + at.Format("2006-01-02 15:04")
		}
		add(class, text, title)
		p.unique = true
	}
	u := s.Upstream
	pushed, ahead := proto.PushedWithoutUpstream(s, p.Base, p.onRemotes)
	switch {
	case u != nil && u.Gone:
		add("warn", "upstream gone", u.GoneText(p.Base))
		p.unique = p.unique || p.Base == nil || p.Base.Ahead > 0
	case u != nil && u.Ahead > 0:
		add("warn", fmt.Sprintf("↑%d unpushed", u.Ahead), "commits not pushed to "+u.Ref)
		p.unique = true
	case ahead > 0:
		add("warn", fmt.Sprintf("↑%d unpushed", ahead), "commits not pushed to "+pushed)
		p.unique = true
	case proto.NeverPushed(s, p.hasRemote, p.Base, p.onRemotes):
		add("warn", "branch never pushed", "")
		p.unique = true
	}
	if n := len(elsewhere); n > 0 {
		add("warn", fmt.Sprintf("%d other branch%s unpushed", n, plural(n, "", "es")), strings.Join(elsewhere, ", "))
		p.unique = true
	}
	if s.Stash != nil {
		add("info", fmt.Sprintf("≡ %d stash", s.Stash.Count), "")
		p.unique = true
	}
	if u != nil && u.Behind > 0 {
		add("info", fmt.Sprintf("↓%d to pull", u.Behind), "as of its last fetch")
	}
	if p.Base != nil && p.Base.Ahead == 0 {
		add("muted", "nothing beyond "+p.Base.Branch, "merged, or nothing committed on it yet")
	}
	if len(p.Badges) == 0 {
		add("clean", "✓ in sync", "")
	}
}
