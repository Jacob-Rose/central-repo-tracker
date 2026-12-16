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
		rs.Canon = c.remoteKey[rs.Name]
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

// RemoteSummary is one remote that some device has configured for a repo,
// with the devices that have something to say about it called out by name.
type RemoteSummary struct {
	Label    string // URL when known, else the remote name
	Names    string // what devices call it, e.g. "origin, home"
	InSync   []string
	Callouts []RemoteCallout
	Without  []string // devices with checkouts of the repo but no such remote
}

// RemoteCallout is one checkout whose work is not fully on the remote.
type RemoteCallout struct {
	Device string
	Branch string
	Status RemoteStatus
}

func (r RemoteStatus) needsLook() bool {
	return r.HeadClass != "clean" || len(r.Unpushed) > 0
}

// buildRemoteSummaries groups every main checkout's push state by remote.
func buildRemoteSummaries(cos []*Checkout) []*RemoteSummary {
	var out []*RemoteSummary
	idx := map[string]*RemoteSummary{}
	names := map[string]map[string]bool{}
	has := map[string]map[string]bool{} // remote key -> device names
	var devices []string
	seenDev := map[string]bool{}
	for _, c := range cos {
		if c.Kind == "linked-worktree" || len(c.Remotes) == 0 {
			continue
		}
		if !seenDev[c.DeviceName] {
			seenDev[c.DeviceName] = true
			devices = append(devices, c.DeviceName)
		}
		done := map[string]bool{} // two names for one repository count once
		for _, st := range c.RemoteStatuses() {
			k := st.Key()
			if done[k] {
				names[k][st.Name] = true
				continue
			}
			done[k] = true
			sum := idx[k]
			if sum == nil {
				sum = &RemoteSummary{Label: c.remoteLabel[st.Name]}
				if sum.Label == "" {
					sum.Label = st.URL
				}
				if sum.Label == "" {
					sum.Label = st.Name
				}
				idx[k] = sum
				names[k] = map[string]bool{}
				has[k] = map[string]bool{}
				out = append(out, sum)
			}
			names[k][st.Name] = true
			has[k][c.DeviceName] = true
			if st.needsLook() {
				br := c.Branch
				if c.Snap.Head.Detached {
					br = "@" + shortOID(c.Snap.Head.OID)
				}
				sum.Callouts = append(sum.Callouts, RemoteCallout{Device: c.DeviceName, Branch: br, Status: st})
			} else {
				sum.InSync = append(sum.InSync, c.DeviceName)
			}
		}
	}
	sort.Strings(devices)
	for k, sum := range idx {
		var ns []string
		for n := range names[k] {
			ns = append(ns, n)
		}
		sort.Strings(ns)
		sum.Names = strings.Join(ns, ", ")
		for _, d := range devices {
			if !has[k][d] {
				sum.Without = append(sum.Without, d)
			}
		}
		sort.Strings(sum.InSync)
		sort.SliceStable(sum.Callouts, func(i, j int) bool { return sum.Callouts[i].Device < sum.Callouts[j].Device })
	}
	return out
}
