package server

import (
	"fmt"
	"sort"
	"strings"
)

// Per-remote push status of one checkout, from its device's remote-tracking
// refs. Answers "has this machine pushed its work to every remote?"

type RemoteStatus struct {
	Name      string
	URL       string // normalized host/owner/name
	UpdatedAt int64  // last fetch/push that moved one of its refs
	Present   int    // local branches that exist on this remote
	InSync    int
	Unpushed  []string // "main ↑2"
	Ahead     int      // commits not pushed, summed over branches
	Behind    int
	Missing   []string // local branches the remote doesn't have
	Head      string   // current branch vs this remote: "✓", "↑2", "↓1", "↑2 ↓1", "not pushed", "" (detached)
	HeadClass string   // clean|warn|info|muted
}

// Key identifies a remote across devices: by URL when known (devices may
// name the same remote differently), else by name.
func (r RemoteStatus) Key() string {
	if r.URL != "" {
		return r.URL
	}
	return "name:" + r.Name
}

func (c *Checkout) RemoteStatuses() []RemoteStatus {
	var out []RemoteStatus
	for _, ri := range c.Remotes {
		rs := RemoteStatus{Name: ri.Name, URL: ri.URL, UpdatedAt: ri.UpdatedAt}
		for _, b := range c.Refs {
			var on *struct{ ahead, behind int }
			for _, br := range b.OnRemotes {
				if br.Remote == ri.Name {
					on = &struct{ ahead, behind int }{br.Ahead, br.Behind}
				}
			}
			isHead := b.Name == c.Snap.Head.Branch && !c.Snap.Head.Detached
			switch {
			case on == nil:
				rs.Missing = append(rs.Missing, b.Name)
				if isHead {
					rs.Head, rs.HeadClass = "not pushed", "warn"
				}
			default:
				rs.Present++
				if on.ahead == 0 && on.behind == 0 {
					rs.InSync++
				}
				if on.ahead > 0 {
					rs.Unpushed = append(rs.Unpushed, fmt.Sprintf("%s ↑%d", b.Name, on.ahead))
					rs.Ahead += on.ahead
				}
				rs.Behind += on.behind
				if isHead {
					rs.Head, rs.HeadClass = abText(on.ahead, on.behind)
				}
			}
		}
		if rs.Present == 0 {
			// Nothing of ours is on it (a fork's upstream, or never pushed).
			rs.HeadClass = "muted"
			if rs.Head == "not pushed" {
				rs.Head = "nothing pushed"
			}
		}
		out = append(out, rs)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func abText(ahead, behind int) (string, string) {
	switch {
	case ahead == 0 && behind == 0:
		return "✓", "clean"
	case ahead > 0 && behind > 0:
		return fmt.Sprintf("↑%d ↓%d", ahead, behind), "warn"
	case ahead > 0:
		return fmt.Sprintf("↑%d", ahead), "warn"
	default:
		return fmt.Sprintf("↓%d", behind), "info"
	}
}

func (r RemoteStatus) Title() string {
	var p []string
	p = append(p, fmt.Sprintf("%d of %d local branches here are on %s, %d in sync", r.Present, r.Present+len(r.Missing), r.Name, r.InSync))
	if len(r.Unpushed) > 0 {
		p = append(p, "unpushed: "+strings.Join(r.Unpushed, ", "))
	}
	if len(r.Missing) > 0 && len(r.Missing) <= 12 {
		p = append(p, "not on this remote: "+strings.Join(r.Missing, ", "))
	} else if len(r.Missing) > 12 {
		p = append(p, fmt.Sprintf("%d branches not on this remote", len(r.Missing)))
	}
	if r.UpdatedAt > 0 {
		p = append(p, "remote refs last updated "+Age(r.UpdatedAt)+" ago (last fetch/push)")
	}
	return strings.Join(p, "\n")
}

// RemoteMatrix lays out every main checkout of a repo against every remote
// any device has configured for it.
type RemoteMatrix struct {
	Cols []RemoteCol
	Rows []RemoteMatrixRow
}

type RemoteCol struct{ Key, Label, Names string }

type RemoteMatrixRow struct {
	C     *Checkout
	Cells []*RemoteStatus
}

func buildRemoteMatrix(cos []*Checkout) *RemoteMatrix {
	m := &RemoteMatrix{}
	idx := map[string]int{}
	names := map[string]map[string]bool{}
	for _, c := range cos {
		if c.Kind == "linked-worktree" || len(c.Remotes) == 0 {
			continue
		}
		row := RemoteMatrixRow{C: c}
		statuses := c.RemoteStatuses()
		for i := range statuses {
			k := statuses[i].Key()
			if _, ok := idx[k]; !ok {
				idx[k] = len(m.Cols)
				label := statuses[i].URL
				if label == "" {
					label = statuses[i].Name
				}
				m.Cols = append(m.Cols, RemoteCol{Key: k, Label: label})
				names[k] = map[string]bool{}
			}
			names[k][statuses[i].Name] = true
		}
		m.Rows = append(m.Rows, row)
		_ = statuses
	}
	if len(m.Cols) == 0 {
		return nil
	}
	for i := range m.Cols {
		var ns []string
		for n := range names[m.Cols[i].Key] {
			ns = append(ns, n)
		}
		sort.Strings(ns)
		m.Cols[i].Names = strings.Join(ns, ", ")
	}
	for ri := range m.Rows {
		cells := make([]*RemoteStatus, len(m.Cols))
		for _, st := range m.Rows[ri].C.RemoteStatuses() {
			st := st
			cells[idx[st.Key()]] = &st
		}
		m.Rows[ri].Cells = cells
	}
	return m
}
