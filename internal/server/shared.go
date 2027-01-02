package server

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Shared copies: one folder on a drive that several devices use, e.g. both
// systems of a dual boot. Each device keeps its own row, and reading them
// combines the rows into the one copy they describe: the newest report wins,
// whichever device sent it, so work finished on one clears everywhere.
// Only one user's devices are combined: when a drive goes between people, each
// keeps their own copy, notices and choice of what to share.
//
// The folder's .git comes with it, and holds the branches of every worktree,
// also of those off the drive that only one system can read. So what the
// newest report says of a branch goes for the worktrees on it too (readRepo);
// their uncommitted files stay as the system that has them last saw them.

// Sharer is another device that has the same copy.
type Sharer struct {
	DeviceID, Name string
	Last           int64
}

// Stale reports whether the device hasn't reported recently.
func (s Sharer) Stale() bool { return (&Checkout{DeviceLast: s.Last}).DeviceStale() }

// sharedID names a shared copy: one user's, on one place of one drive.
type sharedID struct {
	uid int64
	key string
}

// mergeShared replaces the rows of each shared copy with its current one.
func mergeShared(all []*Checkout) []*Checkout {
	groups := map[sharedID][]*Checkout{}
	for _, c := range all {
		if c.SharedKey != "" {
			id := sharedID{c.UserID, c.SharedKey}
			groups[id] = append(groups[id], c)
		}
	}
	return slices.DeleteFunc(all, func(c *Checkout) bool {
		g := groups[sharedID{c.UserID, c.SharedKey}]
		if c.SharedKey == "" || len(g) < 2 {
			return false
		}
		if currentCopy(g) != c {
			return true
		}
		c.takeRefs(g)
		for _, o := range g {
			// The lowest id names the copy, so its attention items stay the
			// same ones when another device takes over reporting it.
			c.SubjectID = min(c.subjectID(), o.ID)
			if o == c {
				continue
			}
			c.aliases = append(c.aliases, o.DeviceID+"/"+o.Key)
			if o.Status == "deleted" {
				continue
			}
			c.SharedWith = append(c.SharedWith, Sharer{DeviceID: o.DeviceID, Name: o.DeviceName, Last: o.DeviceLast})
			if o.Status == "live" && c.Status == "live" {
				c.LastAct = max(c.LastAct, o.LastAct)
			}
		}
		return false
	})
}

// currentCopy picks the row that says how a shared copy is now.
func currentCopy(g []*Checkout) *Checkout {
	// Seen on the drive (or seen to be gone from it), then couldn't be read,
	// then not plugged in, then no longer tracked by that device.
	rank := func(c *Checkout) (int, int64) {
		switch {
		case c.Status == "live" && c.Snap.Error == "":
			return 3, c.ObservedAt
		case c.Status == "deleted" && c.Gone:
			return 3, c.UpdatedAt
		case c.Status == "live":
			return 2, c.ObservedAt
		case c.Status == "offline":
			return 1, c.ObservedAt
		}
		return 0, c.UpdatedAt
	}
	best := g[0]
	for _, c := range g[1:] {
		r, at := rank(c)
		if br, bat := rank(best); r > br || r == br && at > bat {
			best = c
		}
	}
	return best
}

// takeRefs gives the current row of a shared copy the newest branches and
// remotes any of its rows g has: they are reported apart from the rest, so
// the current row's own can be older.
func (c *Checkout) takeRefs(g []*Checkout) {
	for _, o := range g {
		if o.Status != "deleted" && o.RefsAt > c.RefsAt {
			c.Refs, c.Remotes, c.FetchedAt, c.RefsAt, c.refsFrom = o.Refs, o.Remotes, o.FetchedAt, o.RefsAt, o.refsFrom
		}
	}
}

// readRepo completes a copy with what its repo's refs, held by its main
// checkout (c itself unless a worktree), say of its current branch: where it
// left the default branch, which remotes have it and, if another device has read them since c was
// reported, its tip and upstream.
func (c *Checkout) readRepo(main *Checkout) {
	s := &c.Snap
	c.hasRemote = len(s.RepoHints.Remotes) > 0 || len(main.Remotes) > 0
	if s.Head.Detached || s.Head.Branch == "" {
		return
	}
	i := slices.IndexFunc(main.Refs, func(b proto.Branch) bool { return b.Name == s.Head.Branch })
	if i < 0 {
		return
	}
	b := main.Refs[i]
	c.Base, c.OnRemotes = b.Base, b.OnRemotes
	if main.refsFrom == c.DeviceID || main.RefsAt <= c.ObservedAt {
		return
	}
	s.Head.OID, s.Upstream = b.OID, nil
	if b.Upstream == "" {
		return
	}
	s.Upstream = &proto.Upstream{Ref: b.Upstream, Ahead: b.Ahead, Behind: b.Behind, Gone: b.UpstreamGone}
	for _, r := range main.Remotes {
		// Remote names can hold slashes: the longest that fits is it.
		if name, ok := strings.CutPrefix(b.Upstream, r.Name+"/"); ok && len(r.Name) > len(s.Upstream.Remote) {
			s.Upstream.Remote, s.Upstream.Branch, s.Upstream.OID = r.Name, name, r.Heads[name]
		}
	}
}

// lastSeenOn is the device that most recently could have reported this copy:
// a shared copy isn't out of reach while any of its devices is around.
func (c *Checkout) lastSeenOn() (id string, at int64) {
	id, at = c.DeviceID, c.DeviceLast
	for _, s := range c.SharedWith {
		if s.Last > at {
			id, at = s.DeviceID, s.Last
		}
	}
	return id, at
}

// subjectID identifies the copy in attention items.
func (c *Checkout) subjectID() int64 {
	if c.SubjectID != 0 {
		return c.SubjectID
	}
	return c.ID
}

// sharedOutdated lists the device's checkouts that another of its user's has since
// reported differently. An agent only sends changes since its own last
// report, so it has to be asked: the copy may be back to how it left it.
func (s *Server) sharedOutdated(ctx context.Context, dev string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.device_id, c.key, c.shared_key, c.status, c.gone, c.observed_at, c.updated_at, c.state,
			COALESCE(r.branches, ''), COALESCE(r.observed_at, 0)
		FROM checkouts c JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		LEFT JOIN repo_refs r ON r.device_id = c.device_id AND r.checkout_key = c.key
		WHERE c.shared_key IN (SELECT shared_key FROM checkouts WHERE device_id = ? AND shared_key != '')
			AND d.user_id IS (SELECT user_id FROM devices WHERE id = ?)
		ORDER BY c.id`, dev, dev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[string][]*Checkout{}
	branches := map[*Checkout]string{}
	for rows.Next() {
		c := &Checkout{}
		var state, refs string
		if err := rows.Scan(&c.DeviceID, &c.Key, &c.SharedKey, &c.Status, &c.Gone, &c.ObservedAt, &c.UpdatedAt, &state, &refs, &c.RefsAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(state), &c.Snap)
		branches[c] = refs
		groups[c.SharedKey] = append(groups[c.SharedKey], c)
	}
	var out []string
	for _, g := range groups {
		cur := currentCopy(g)
		for _, c := range g {
			if c.DeviceID != dev || c.Status != "live" || c.Snap.Error != "" {
				continue
			}
			if c != cur && (cur.Status != "live" || !sameWork(&c.Snap, &cur.Snap)) ||
				slices.ContainsFunc(g, func(o *Checkout) bool {
					return o.Status != "deleted" && o.RefsAt > c.RefsAt && branches[o] != branches[c]
				}) {
				out = append(out, c.Key)
			}
		}
	}
	return out, rows.Err()
}

// sameWork reports whether two devices describe the same state of a copy,
// apart from what differs between them anyway (paths, keys, privacy).
func sameWork(a, b *proto.Snapshot) bool {
	return a.Head == b.Head && a.Counts == b.Counts && a.Op == b.Op &&
		reflect.DeepEqual(a.Upstream, b.Upstream) && reflect.DeepEqual(a.Stash, b.Stash)
}
