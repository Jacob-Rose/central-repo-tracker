package proto

import (
	"fmt"
	"sort"
)

// RemoteStatus is one checkout's push state against one remote, computed
// from RepoRefs. Shared by the server UI and the local `stray ui`.
type RemoteStatus struct {
	Name string
	URL  string // normalized host/owner/name
	// Canon identifies the repository the remote points at when the server
	// knows more than the URL (another host name for the same forge, a
	// differently cased path). Empty in the local UI.
	Canon     string
	UpdatedAt int64 // last fetch/push that moved one of its refs
	Present   int   // local branches that exist on this remote
	InSync    int
	Unpushed  []string // "main ↑2"
	Ahead     int      // commits not pushed, summed over branches
	Behind    int
	Missing   []string // local branches the remote doesn't have
	Head      string   // current branch vs this remote: "✓", "↑2", "↓1", "↑2 ↓1", "not pushed", "nothing pushed", ""
	HeadClass string   // clean|warn|info|muted
}

// Key identifies a remote across devices: by the repository it points at
// when known, else by URL (devices may name the same remote differently),
// else by name.
func (r RemoteStatus) Key() string {
	if r.Canon != "" {
		return r.Canon
	}
	if r.URL != "" {
		return r.URL
	}
	return "name:" + r.Name
}

// RemoteStatuses evaluates every remote for a checkout whose current branch
// is head.Branch, given its repo's branches and remotes.
func RemoteStatuses(head Head, branches []Branch, remotes []RemoteInfo) []RemoteStatus {
	var out []RemoteStatus
	for _, ri := range remotes {
		rs := RemoteStatus{Name: ri.Name, URL: ri.URL, UpdatedAt: ri.UpdatedAt}
		for _, b := range branches {
			var on *BranchRemote
			for i := range b.OnRemotes {
				if b.OnRemotes[i].Remote == ri.Name {
					on = &b.OnRemotes[i]
				}
			}
			isHead := b.Name == head.Branch && !head.Detached
			if on == nil {
				rs.Missing = append(rs.Missing, b.Name)
				if isHead {
					rs.Head, rs.HeadClass = "not pushed", "warn"
				}
				continue
			}
			rs.Present++
			if on.Ahead == 0 && on.Behind == 0 {
				rs.InSync++
			}
			if on.Ahead > 0 {
				rs.Unpushed = append(rs.Unpushed, fmt.Sprintf("%s ↑%d", b.Name, on.Ahead))
				rs.Ahead += on.Ahead
			}
			rs.Behind += on.Behind
			if isHead {
				rs.Head, rs.HeadClass = abText(on.Ahead, on.Behind)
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
