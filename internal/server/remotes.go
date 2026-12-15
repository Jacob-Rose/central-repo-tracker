package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Per-remote push status of one checkout, from its device's remote-tracking
// refs. Answers "has this machine pushed its work to every remote?"

// RemoteStatus adds display helpers to proto.RemoteStatus.
type RemoteStatus struct{ proto.RemoteStatus }

func (c *Checkout) RemoteStatuses() []RemoteStatus {
	var out []RemoteStatus
	for _, rs := range proto.RemoteStatuses(c.Snap.Head, c.Refs, c.Remotes) {
		out = append(out, RemoteStatus{rs})
	}
	return out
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
