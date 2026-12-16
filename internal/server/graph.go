package server

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The repo page's commit graph: every copy's recent commits (proto.RepoRefs.
// Graph) joined by SHA, laid out in lanes like `git log --graph`, and drawn
// as SVG. The page re-renders on every change, so the graph is live.

const (
	graphRowH  = 26 // px; matches .graph-rows li in app.css
	graphLaneW = 14 // px
	graphPad   = 8  // px left of the first lane
	// graphMaxRows bounds the rows drawn across all copies.
	graphMaxRows = 200
	// graphMaxLanes bounds the lanes drawn; commits on further lanes are
	// drawn on the last one.
	graphMaxLanes = 16
	graphColors   = 8 // .lane-0 … .lane-7
)

// Graph is a laid-out commit graph.
type Graph struct {
	Rows      []GraphRow
	Edges     []GraphEdge
	Width     int // px of the lanes
	Height    int
	Truncated bool // history continues below the last row
	Subjects  bool // some commit has a subject
	Unpushed  bool // some commit is on no remote
	Wip       bool // some row is a copy's uncommitted changes
}

type GraphRow struct {
	OID, Short string
	At         int64
	Subject    string
	X, Y       int
	Color      int
	Merge      bool
	Labels     []GraphLabel
	// Wip: not a commit but a copy's uncommitted changes, on top of its HEAD.
	Wip bool
	// Unpushed: on no remote, as of devices' last fetch (only when some
	// remote's branches are known).
	Unpushed bool
}

// GraphLabel is a ref pointing at a commit.
type GraphLabel struct {
	Text  string
	Class string // branch | current | remote | head | agent | wip
	Title string
}

type GraphEdge struct {
	D     string // SVG path
	Color int
	Wip   bool // from uncommitted changes to their HEAD
}

// wipNode is a checkout's uncommitted changes, drawn as a row on its HEAD.
type wipNode struct {
	Head   string
	At     int64
	Text   string
	Labels []GraphLabel
}

// graphWips is the uncommitted work of each checkout in cos.
func graphWips(cos []*Checkout) []wipNode {
	var out []wipNode
	for _, c := range cos {
		n := c.Snap.Counts
		stash := 0
		if c.Snap.Stash != nil {
			stash = c.Snap.Stash.Count
		}
		if c.Snap.Head.OID == "" || !n.Dirty() && stash == 0 {
			continue
		}
		var parts []string
		for _, p := range []struct {
			n    int
			what string
		}{{n.Conflicted, "conflicted"}, {n.Staged, "staged"}, {n.Unstaged, "modified"}, {n.Untracked, "untracked"}, {n.Redacted, "hidden"}} {
			if p.n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
			}
		}
		text := "Uncommitted: " + strings.Join(parts, ", ")
		if !n.Dirty() {
			text = "Stashed only"
		}
		if stash > 0 {
			text += fmt.Sprintf(" · %d stash%s", stash, plural(stash, "", "es"))
		}
		where := c.DeviceName + " " + c.Path
		ls := []GraphLabel{{Text: c.DeviceName, Class: "wip", Title: where}}
		if c.Snap.Agent != nil {
			ls = append(ls, GraphLabel{Text: c.Snap.Agent.Tool, Class: "agent", Title: c.Snap.Agent.Tool + " working in " + where})
		}
		at := c.LastAct
		if at == 0 {
			at = c.ObservedAt
		}
		out = append(out, wipNode{Head: c.Snap.Head.OID, At: at, Text: text, Labels: ls})
	}
	return out
}

// GraphAgent is a coding agent working in one of the repo's checkouts.
type GraphAgent struct {
	Tool, Device, Path, Branch string
	Dirty                      bool
	Ahead                      int
	LastAct                    int64
	Active                     bool // touched in the last two hours
}

// repoAgents lists the checkouts a coding agent works in, most recent first.
func repoAgents(cos []*Checkout) []GraphAgent {
	var out []GraphAgent
	active := time.Now().Add(-2 * time.Hour).Unix()
	for _, c := range cos {
		if c.Snap.Agent == nil {
			continue
		}
		br := c.Snap.Head.Branch
		if br == "" {
			br = "detached at " + shortOID(c.Snap.Head.OID)
		}
		out = append(out, GraphAgent{Tool: c.Snap.Agent.Tool, Device: c.DeviceName, Path: c.Path, Branch: br,
			Dirty: c.Snap.Counts.Dirty(), Ahead: upAhead(&c.Snap), LastAct: c.LastAct, Active: c.LastAct >= active})
	}
	slices.SortStableFunc(out, func(a, b GraphAgent) int { return cmp.Compare(b.LastAct, a.LastAct) })
	return out
}

// capGraph bounds a graph an agent sent, and never returns nil (so it is
// stored as []).
func capGraph(g []proto.GraphCommit) []proto.GraphCommit {
	if len(g) > proto.MaxGraphCommits {
		g = g[:proto.MaxGraphCommits]
	}
	out := make([]proto.GraphCommit, 0, len(g))
	for _, c := range g {
		if len(c.OID) < 7 || len(c.OID) > 64 {
			continue
		}
		if len(c.Parents) > 8 {
			c.Parents = c.Parents[:8]
		}
		if len(c.Subject) > proto.MaxGraphSubject+3 { // +3: the "…" agents add
			c.Subject = c.Subject[:proto.MaxGraphSubject]
		}
		out = append(out, c)
	}
	return out
}

// repoGraph builds the commit graph of a repo from its copies' graphs,
// labeled with the branches, remote-tracking refs and checked-out HEADs in
// cos (the repo's checkouts). Returns nil when no copy sent a graph.
func (s *Server) repoGraph(ctx context.Context, repoID int64, cos []*Checkout) (*Graph, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.graph FROM repo_refs r
		JOIN checkouts c ON c.device_id = r.device_id AND c.key = r.checkout_key
		JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		WHERE c.repo_id = ? AND c.status != 'deleted'`, repoID)
	if err != nil {
		return nil, err
	}
	var graphs [][]proto.GraphCommit
	for rows.Next() {
		var js string
		if err := rows.Scan(&js); err != nil {
			rows.Close()
			return nil, err
		}
		var g []proto.GraphCommit
		if json.Unmarshal([]byte(js), &g) == nil && len(g) > 0 {
			graphs = append(graphs, g)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var tips []string
	for _, c := range cos {
		for _, r := range c.Remotes {
			for _, oid := range r.Heads {
				tips = append(tips, oid)
			}
		}
	}
	return layoutGraph(graphs, graphLabels(cos), graphWips(cos), tips), nil
}

// graphLabels maps commit SHAs to the refs pointing at them, across devices.
func graphLabels(cos []*Checkout) map[string][]GraphLabel {
	type key struct{ oid, text, class string }
	devs := map[key][]string{}
	var order []key
	add := func(k key, dev string) {
		if _, ok := devs[k]; !ok {
			order = append(order, k)
		}
		if dev != "" && !slices.Contains(devs[k], dev) {
			devs[k] = append(devs[k], dev)
		}
	}
	// What each device has checked out: branch → where.
	current := map[string]bool{} // device/branch
	for _, c := range cos {
		if c.Snap.Head.Branch != "" {
			current[c.DeviceID+"/"+c.Snap.Head.Branch] = true
		}
	}
	for _, c := range cos {
		for _, b := range c.Refs {
			class := "branch"
			if current[c.DeviceID+"/"+b.Name] {
				class = "current"
			}
			add(key{b.OID, b.Name, class}, c.DeviceName)
		}
		for _, r := range c.Remotes {
			for b, oid := range r.Heads {
				add(key{oid, r.Name + "/" + b, "remote"}, "")
			}
		}
		if c.Snap.Head.Branch == "" && c.Snap.Head.OID != "" {
			add(key{c.Snap.Head.OID, "HEAD", "head"}, c.DeviceName)
		}
		// An agent with uncommitted work is shown on that work instead.
		if c.Snap.Agent != nil && c.Snap.Head.OID != "" && !c.Snap.Counts.Dirty() {
			add(key{c.Snap.Head.OID, c.Snap.Agent.Tool, "agent"}, c.DeviceName)
		}
	}
	// A branch checked out on one device and only present on another is
	// one label, marked current.
	merged := map[key]bool{}
	for _, k := range order {
		if k.class == "branch" {
			if cur := (key{k.oid, k.text, "current"}); devs[cur] != nil {
				devs[cur] = append(devs[cur], devs[k]...)
				merged[k] = true
			}
		}
	}
	rank := map[string]int{"agent": 0, "current": 1, "head": 2, "branch": 3, "remote": 4}
	slices.SortStableFunc(order, func(a, b key) int {
		return cmp.Or(cmp.Compare(rank[a.class], rank[b.class]), cmp.Compare(a.text, b.text))
	})
	out := map[string][]GraphLabel{}
	for _, k := range order {
		if merged[k] {
			continue
		}
		l := GraphLabel{Text: k.text, Class: k.class}
		switch k.class {
		case "current":
			l.Title = "checked out on " + strings.Join(devs[k], ", ")
		case "branch":
			l.Title = "on " + strings.Join(devs[k], ", ")
		case "head":
			l.Title = "detached HEAD on " + strings.Join(devs[k], ", ")
		case "remote":
			l.Title = "remote-tracking, as of the last fetch"
		case "agent":
			l.Title = k.text + " working on " + strings.Join(devs[k], ", ")
		}
		if k.class != "remote" && len(devs[k]) > 0 {
			l.Text += " · " + strings.Join(devs[k], ", ")
		}
		out[k.oid] = append(out[k.oid], l)
	}
	return out
}

// layoutGraph joins graphs by SHA, orders the commits newest first with
// every child before its parents, and assigns each a lane.
// wips become rows above their HEADs; commits not reachable from remoteTips
// are marked unpushed.
func layoutGraph(graphs [][]proto.GraphCommit, labels map[string][]GraphLabel, wips []wipNode, remoteTips []string) *Graph {
	commits := map[string]*proto.GraphCommit{}
	for _, g := range graphs {
		for i := range g {
			c := &g[i]
			if have := commits[c.OID]; have == nil {
				commits[c.OID] = c
			} else if have.Subject == "" && c.Subject != "" {
				have.Subject = c.Subject
			}
		}
	}
	if len(commits) == 0 {
		return nil
	}
	pushed := map[string]bool{}
	for stack := slices.Clone(remoteTips); len(stack) > 0; {
		oid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if c := commits[oid]; c != nil && !pushed[oid] {
			pushed[oid] = true
			stack = append(stack, c.Parents...)
		}
	}
	wipOf := map[string]wipNode{}
	for i, w := range wips {
		if commits[w.Head] == nil {
			continue // HEAD is older than the graph reaches
		}
		oid := fmt.Sprintf("wip:%d", i)
		commits[oid] = &proto.GraphCommit{OID: oid, Parents: []string{w.Head}, At: w.At, Subject: w.Text}
		wipOf[oid] = w
	}
	order := topoOrder(commits)
	g := &Graph{}
	if len(order) > graphMaxRows {
		order, g.Truncated = order[:graphMaxRows], true
	}
	row := map[string]int{}
	for i, c := range order {
		row[c.OID] = i
	}

	type pending struct {
		r, lane, carrier int
		wip              bool
	}
	var lanes []string // the commit each lane leads down to; "" = free
	waiting := map[string][]pending{}
	free := func() int {
		if i := slices.Index(lanes, ""); i >= 0 {
			return i
		}
		if len(lanes) < graphMaxLanes {
			lanes = append(lanes, "")
			return len(lanes) - 1
		}
		return len(lanes) - 1
	}
	used := 0
	for r, c := range order {
		lane := slices.Index(lanes, c.OID)
		if lane < 0 {
			lane = free()
		}
		// Every lane leading here ends here.
		for i := range lanes {
			if lanes[i] == c.OID {
				lanes[i] = ""
			}
		}
		for _, p := range waiting[c.OID] {
			g.Edges = append(g.Edges, GraphEdge{D: edgePath(p.r, p.lane, p.carrier, r, lane), Color: p.carrier % graphColors, Wip: p.wip})
		}
		delete(waiting, c.OID)
		gr := GraphRow{
			OID: c.OID, Short: shortOID(c.OID), At: c.At, Subject: c.Subject,
			X: laneX(lane), Y: rowY(r), Color: lane % graphColors, Merge: len(c.Parents) > 1,
			Labels: labels[c.OID],
		}
		if w, ok := wipOf[c.OID]; ok {
			gr.Wip, gr.Short, gr.Labels = true, "", w.Labels
			g.Wip = true
		} else {
			gr.Unpushed = len(remoteTips) > 0 && !pushed[c.OID]
			g.Unpushed = g.Unpushed || gr.Unpushed
			g.Subjects = g.Subjects || c.Subject != ""
		}
		g.Rows = append(g.Rows, gr)
		for k, p := range c.Parents {
			// The first parent continues straight down (lanes leading to
			// one commit meet at it); others join a lane already leading
			// there, else take a free one.
			carrier := -1
			if k == 0 && lanes[lane] == "" {
				carrier = lane
			} else if carrier = slices.Index(lanes, p); carrier < 0 {
				carrier = free()
			}
			lanes[carrier] = p
			waiting[p] = append(waiting[p], pending{r, lane, carrier, gr.Wip})
		}
		used = max(used, len(lanes))
	}
	// Parents below the last row: their lanes run off the bottom.
	g.Height = rowY(len(order)-1) + graphRowH/2
	var below []string
	for p := range waiting {
		below = append(below, p)
	}
	slices.Sort(below)
	for _, p := range below {
		for _, w := range waiting[p] {
			g.Edges = append(g.Edges, GraphEdge{D: edgeOff(w.r, w.lane, w.carrier, g.Height), Color: w.carrier % graphColors, Wip: w.wip})
		}
		g.Truncated = true
	}
	g.Width = laneX(max(used, 1)-1) + graphLaneW
	return g
}

func laneX(l int) int { return graphPad + l*graphLaneW }
func rowY(r int) int  { return r*graphRowH + graphRowH/2 }

// edgePath draws a child (r1, l1) → parent (r2, l2) edge that runs down
// lane c in between.
func edgePath(r1, l1, c, r2, l2 int) string {
	x1, y1, xc, x2, y2 := laneX(l1), rowY(r1), laneX(c), laneX(l2), rowY(r2)
	h := graphRowH / 2
	if r2 == r1+1 {
		if l1 == l2 {
			return fmt.Sprintf("M%d %dV%d", x1, y1, y2)
		}
		return fmt.Sprintf("M%d %dC%d %d %d %d %d %d", x1, y1, x1, y1+h, x2, y2-h, x2, y2)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "M%d %d", x1, y1)
	top, bottom := rowY(r1+1), rowY(r2-1)
	if c != l1 {
		fmt.Fprintf(&b, "C%d %d %d %d %d %d", x1, y1+h, xc, top-h, xc, top)
	}
	fmt.Fprintf(&b, "V%d", bottom)
	if c != l2 {
		fmt.Fprintf(&b, "C%d %d %d %d %d %d", xc, bottom+h, x2, y2-h, x2, y2)
	} else {
		fmt.Fprintf(&b, "V%d", y2)
	}
	return b.String()
}

// edgeOff draws an edge to a parent below the graph.
func edgeOff(r1, l1, c, bottom int) string {
	x1, y1, xc := laneX(l1), rowY(r1), laneX(c)
	if c == l1 {
		return fmt.Sprintf("M%d %dV%d", x1, y1, bottom)
	}
	h := graphRowH / 2
	return fmt.Sprintf("M%d %dC%d %d %d %d %d %dV%d", x1, y1, x1, y1+h, xc, y1+h, xc, min(y1+graphRowH, bottom), bottom)
}

// topoOrder orders commits newest first, every child before its parents
// (git log --date-order).
func topoOrder(commits map[string]*proto.GraphCommit) []*proto.GraphCommit {
	children := map[string]int{}
	for _, c := range commits {
		for _, p := range slices.Compact(slices.Clone(c.Parents)) {
			if commits[p] != nil {
				children[p]++
			}
		}
	}
	h := &commitHeap{}
	for oid, c := range commits {
		if children[oid] == 0 {
			heap.Push(h, c)
		}
	}
	out := make([]*proto.GraphCommit, 0, len(commits))
	for h.Len() > 0 {
		c := heap.Pop(h).(*proto.GraphCommit)
		out = append(out, c)
		for _, p := range slices.Compact(slices.Clone(c.Parents)) {
			if pc := commits[p]; pc != nil {
				if children[p]--; children[p] == 0 {
					heap.Push(h, pc)
				}
			}
		}
	}
	return out
}

type commitHeap []*proto.GraphCommit

func (h commitHeap) Len() int { return len(h) }
func (h commitHeap) Less(i, j int) bool {
	if h[i].At != h[j].At {
		return h[i].At > h[j].At
	}
	return h[i].OID < h[j].OID
}
func (h commitHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *commitHeap) Push(x any)   { *h = append(*h, x.(*proto.GraphCommit)) }
func (h *commitHeap) Pop() any {
	old := *h
	c := old[len(old)-1]
	*h = old[:len(old)-1]
	return c
}
