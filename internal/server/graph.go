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

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The repo page's commit graph: every copy's recent commits (proto.RepoRefs.
// Graph) joined by SHA, laid out in lanes like `git log --graph`, and drawn
// as SVG. The page re-renders on every change, so the graph is live.

const (
	graphRowH  = 26 // px; matches .graph-rows li in app.css
	graphLaneW = 14 // px
	graphPad   = 8  // px left of the first lane
	// The horizontal view: oldest commit on the left, a lane per row.
	graphColW   = 34  // px per commit: angled labels 34·sin 35° ≈ 19px apart
	graphHLaneH = 22  // px per lane
	graphHTop   = 84  // px above the first lane, for tip labels
	graphHRight = 160 // px right of the newest commit, for its label and description
	graphHDescH = 122 // px below the last lane, for angled descriptions
	graphHDesc  = 30  // runes of a description in the horizontal view
	graphHTag   = 16  // runes of a tip label
	// activeFor is how recent a checkout's last activity must be for an
	// agent or uncommitted changes to count as being worked on now.
	activeFor = 10 * 60 // seconds
	// The graph starts with graphRowsStep rows and grows by as many each
	// time it's scrolled to its oldest end, up to graphRowsMax.
	graphRowsStep = 60
	graphRowsMax  = 1200
	// Squashed, rows are still counted in commits, of which it takes more
	// to fill the view. forgeHistoryPerView pages must cover a step.
	graphSquashStep = 120
	// graphLabelsShown is how many refs a list row prints before "+n", so
	// a commit many refs point at still has room for its description.
	graphLabelsShown = 3
	// graphMaxLanes bounds the lanes drawn; commits on further lanes are
	// drawn on the last one.
	graphMaxLanes = 16
	graphColors   = 8 // .lane-0 … .lane-7
)

// Graph is a laid-out commit graph.
type Graph struct {
	Rows   []GraphRow
	Edges  []GraphEdge
	Width  int // px of the lanes
	Height int
	// The horizontal view of the same layout.
	HEdges          []GraphEdge
	HWidth, HHeight int
	HTagY           int  // baseline of the tip labels
	HDescY          int  // baseline of the descriptions
	Truncated       bool // history continues below the last row
	More            bool // older rows can be loaded (on scrolling to the old end)
	Subjects        bool // some commit has a subject
	Unpushed        bool // some commit is on no remote
	Wip             bool // some row is a copy's uncommitted changes
	Landed          bool // some branch is joined to the commit it was squash-merged as
	Squashed        bool // runs of commits are folded into one row each
}

type GraphRow struct {
	OID, Short string
	At         int64
	Subject    string
	X, Y       int
	HX, HY     int // in the horizontal view
	Color      int
	Merge      bool
	Labels     []GraphLabel
	// Wip: not a commit but a copy's uncommitted changes, on top of its HEAD.
	Wip bool
	// Unpushed: on no remote, as of devices' last fetch (only when some
	// remote's branches are known).
	Unpushed bool
	// Landed names the pull requests that landed as this commit without git
	// recording a merge.
	Landed []string
	// ActAt is when a wip row's checkout was last worked on.
	ActAt int64
	// Folded is, in a squashed graph, every commit this row stands for,
	// newest first (the row's own is the first); nil for a single commit.
	Folded []*proto.GraphCommit
}

const noDescription = "(no description)"

// Desc is the text by the point in the horizontal view.
func (r GraphRow) Desc() string {
	d := r.Subject
	if r.Wip {
		return "" // its tag says so
	}
	if d == "" {
		d = noDescription
	}
	if n := len(r.Folded); n > 0 {
		d = fmt.Sprintf("%d× %s", n, d)
	}
	if rs := []rune(d); len(rs) > graphHDesc {
		d = strings.TrimRight(string(rs[:graphHDesc-1]), " ") + "…"
	}
	return d
}

// ShownLabels are the refs a list row prints.
func (r GraphRow) ShownLabels() []GraphLabel {
	return r.Labels[:min(len(r.Labels), graphLabelsShown)]
}

// HiddenLabels names the rest.
func (r GraphRow) HiddenLabels() []string {
	var out []string
	for _, l := range r.Labels[len(r.ShownLabels()):] {
		out = append(out, l.Text)
	}
	return out
}

// Tip is the hover text for the row's point: everything the horizontal view
// has no room to print.
func (r GraphRow) Tip() string {
	var b strings.Builder
	switch {
	case r.Wip:
		b.WriteString(r.Subject)
	case len(r.Folded) > 0:
		fmt.Fprintf(&b, "%d commits · %s to %s", len(r.Folded), ago(r.Folded[len(r.Folded)-1].At), ago(r.At))
	default:
		b.WriteString(r.Short + " · " + ago(r.At) + "\n" + cmp.Or(r.Subject, noDescription))
	}
	for _, l := range r.Labels {
		name, devs, _ := strings.Cut(l.Text, " · ")
		if l.Title == "" && devs != "" {
			name = l.Text
		}
		b.WriteString("\n" + name)
		if l.Title != "" {
			b.WriteString(" (" + l.Title + ")")
		}
		if l.ActAt != 0 && l.Class != "wip" || l.Class == "wip" && len(r.Labels) == 1 {
			b.WriteString(" · " + activity(l.ActAt))
		}
	}
	for _, l := range r.Landed {
		b.WriteString("\nMerges " + l)
	}
	if r.Unpushed {
		b.WriteString("\nOn no remote yet")
	}
	if len(r.Folded) > 0 {
		b.WriteString("\n")
		for _, c := range r.Folded {
			b.WriteString("\n" + shortOID(c.OID) + "  " + cmp.Or(c.Subject, noDescription))
		}
	}
	return b.String()
}

// working reports whether a checkout last active at at is being worked on.
func working(at int64) bool { return at > 0 && time.Now().Unix()-at < activeFor }

// activity says whether a checkout is being worked on, or how long it has
// sat: "working", "idle 25m". The page's script keeps it current between
// renders.
func activity(at int64) string {
	if working(at) {
		return "working"
	}
	return "idle " + Age(at)
}

func ago(at int64) string {
	if a := Age(at); a != "just now" && a != "never" {
		return a + " ago"
	} else {
		return a
	}
}

// Tag is the label printed by the point in the horizontal view: the
// highest-ranked ref, shortened; nil for none.
func (r GraphRow) Tag() *GraphLabel {
	if r.Wip {
		return &GraphLabel{Text: "uncommitted", Class: "wip", ActAt: r.ActAt}
	}
	if len(r.Labels) == 0 {
		return nil
	}
	l := r.Labels[0]
	l.Text, _, _ = strings.Cut(l.Text, " · ") // devices are in the tooltip
	if rs := []rune(l.Text); len(rs) > graphHTag {
		l.Text = string(rs[:graphHTag-1]) + "…"
	}
	return &l
}

// GraphLabel is a ref pointing at a commit.
type GraphLabel struct {
	Text   string
	Class  string // branch | current | remote | forge | head | agent | wip | merged
	Title  string
	Branch string // the branch it is, without remote or devices; "" for other things
	ActAt  int64  // agent and wip: the checkout's last activity, to show working or idle
}

type GraphEdge struct {
	D     string // SVG path
	Color int
	Wip   bool // from uncommitted changes to their HEAD
	// Landed: from a squash- or rebase-merged branch's commit on the base
	// branch to the branch. The forge says so; git has no such parent.
	Landed bool
}

// wipNode is a checkout's uncommitted changes, drawn as a row on its HEAD.
type wipNode struct {
	Head   string
	At     int64 // the checkout's last activity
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
		where := strings.TrimSpace(c.DeviceName + " " + c.Path)
		at := c.LastAct
		if at == 0 {
			at = c.ObservedAt
		}
		ls := []GraphLabel{{Text: c.DeviceName, Class: "wip", Title: where, ActAt: at}}
		if c.Snap.Agent != nil {
			ls = append(ls, GraphLabel{Text: c.Snap.Agent.Tool, Class: "agent", Title: c.Snap.Agent.Tool + " in " + where, ActAt: at})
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
	Active                     bool // worked on in the last activeFor seconds
}

// repoAgents lists the checkouts a coding agent works in, most recent first.
func repoAgents(cos []*Checkout) []GraphAgent {
	var out []GraphAgent
	active := time.Now().Unix() - activeFor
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
// cos (the repo's checkouts, with withShared). Returns nil when no copy sent a graph.
// It also holds older history read from a forge copy (fetch: reading more
// from the forge first, as needed), so a repo only on forges has one too.
// rows is how many commits to draw; squash folds runs of them together.
func (s *Server) repoGraph(ctx context.Context, repoID int64, cos []*Checkout, rows int, fetch, squash bool) (*Graph, error) {
	// A shared copy's graph comes from the device that reported it last.
	stale := map[string]bool{}
	for _, c := range cos {
		for _, a := range c.aliases {
			stale[a] = true
		}
	}
	own, args := scope(ctx, ownDevice)
	if me := viewer(ctx); me.seesShared() {
		own, args = ` AND (d.user_id = ? OR (`+sharedSQL+`))`, []any{me.ID}
	}
	q, err := s.DB.QueryContext(ctx, `SELECT r.device_id || '/' || r.checkout_key, r.graph, COALESCE(d.user_id, 0) FROM repo_refs r
		JOIN checkouts c ON c.device_id = r.device_id AND c.key = r.checkout_key
		JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		JOIN repos rp ON rp.id = c.repo_id
		LEFT JOIN repo_sharing sh ON sh.repo_id = c.repo_id AND sh.user_id = d.user_id
		WHERE c.repo_id = ? AND c.status != 'deleted'`+own, append([]any{repoID}, args...)...)
	if err != nil {
		return nil, err
	}
	var graphs [][]proto.GraphCommit
	for q.Next() {
		var key, js string
		var uid int64
		if err := q.Scan(&key, &js, &uid); err != nil {
			q.Close()
			return nil, err
		}
		if stale[key] {
			continue
		}
		var g []proto.GraphCommit
		if json.Unmarshal([]byte(js), &g) == nil && len(g) > 0 {
			// Others share the shape of their work, not what it says.
			if me := viewer(ctx); me.seesShared() && uid != me.ID {
				for i := range g {
					g[i].Subject = ""
				}
			}
			graphs = append(graphs, g)
		}
	}
	q.Close()
	if err := q.Err(); err != nil {
		return nil, err
	}
	history, forgeTips, forgeMore := s.forgeHistory(ctx, repoID, rows+graphRowsStep, fetch)
	if len(history) > 0 {
		graphs = append(graphs, history)
	}
	var tips []string
	for _, t := range forgeTips {
		tips = append(tips, t.OID)
	}
	for _, c := range cos {
		for _, r := range c.Remotes {
			for _, oid := range r.Heads {
				tips = append(tips, oid)
			}
		}
	}
	merges, err := s.repoMerges(ctx, repoID)
	if err != nil {
		return nil, err
	}
	o := graphOpts{Squash: squash, Merges: merges, Main: s.mainBranch(ctx, repoID, cos)}
	for _, t := range forgeTips {
		if t.Branch == o.Main {
			o.MainTips = append(o.MainTips, t.OID)
		}
	}
	for _, c := range cos {
		for _, r := range c.Remotes {
			if oid := r.Heads[o.Main]; oid != "" {
				o.MainTips = append(o.MainTips, oid)
			}
		}
		for _, b := range c.Refs {
			if b.Name == o.Main {
				o.MainLocal = append(o.MainLocal, b.OID)
			}
		}
	}
	g := layoutGraph(graphs, graphLabels(cos, forgeTips), graphWips(cos), tips, rows, o)
	if g != nil && forgeMore {
		g.More = true
	}
	return g, nil
}

// mainBranch is the repo's default branch: as a forge has it, else as the
// devices' remotes do, else a branch with a usual name; "" for none.
func (s *Server) mainBranch(ctx context.Context, repoID int64, cos []*Checkout) string {
	own, args := scope(ctx, ownForge)
	var name string
	_ = s.DB.QueryRowContext(ctx, `SELECT fr.default_branch FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.repo_id = ? AND fr.default_branch != ''`+own+` ORDER BY fr.mirror, fr.pushed_at DESC, fr.id LIMIT 1`,
		append([]any{repoID}, args...)...).Scan(&name)
	if name != "" {
		return name
	}
	has := map[string]bool{}
	for _, c := range cos {
		for _, b := range c.Refs {
			if b.Base != nil && b.Base.Branch != "" {
				return b.Base.Branch
			}
			has[b.Name] = true
		}
	}
	for _, n := range []string{"main", "master"} {
		if has[n] {
			return n
		}
	}
	return ""
}

// graphLabels maps commit SHAs to the refs pointing at them, across devices.
// Forge branch tips are labeled too, unless a device's remote-tracking ref
// already names that branch at that commit.
func graphLabels(cos []*Checkout, forgeTips []forgeTip) map[string][]GraphLabel {
	type key struct{ oid, text, class, branch string }
	devs := map[key][]string{}
	actAt := map[key]int64{}
	var order []key
	add := func(k key, dev string) {
		if _, ok := devs[k]; !ok {
			order = append(order, k)
		}
		if dev != "" && !slices.Contains(devs[k], dev) {
			devs[k] = append(devs[k], dev)
		}
	}
	tracked := map[string]bool{} // oid NUL branch, from remote-tracking refs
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
			add(key{b.OID, b.Name, class, b.Name}, c.DeviceName)
		}
		for _, r := range c.Remotes {
			if c.Other {
				break // which remotes others have isn't shown
			}
			for b, oid := range r.Heads {
				add(key{oid, r.Name + "/" + b, "remote", b}, "")
				tracked[oid+"\x00"+b] = true
			}
		}
		if c.Snap.Head.Branch == "" && c.Snap.Head.OID != "" {
			add(key{c.Snap.Head.OID, "HEAD", "head", ""}, c.DeviceName)
		}
		// An agent with uncommitted work is shown on that work instead.
		if c.Snap.Agent != nil && c.Snap.Head.OID != "" && !c.Snap.Counts.Dirty() {
			k := key{c.Snap.Head.OID, c.Snap.Agent.Tool, "agent", ""}
			add(k, c.DeviceName)
			actAt[k] = max(actAt[k], c.LastAct)
		}
	}
	for _, t := range forgeTips {
		if !tracked[t.OID+"\x00"+t.Branch] {
			add(key{t.OID, t.Host + ":" + t.Branch, "forge", t.Branch}, "")
		}
	}
	// A branch checked out on one device and only present on another is
	// one label, marked current.
	merged := map[key]bool{}
	for _, k := range order {
		if k.class == "branch" {
			if cur := (key{k.oid, k.text, "current", k.branch}); devs[cur] != nil {
				devs[cur] = append(devs[cur], devs[k]...)
				merged[k] = true
			}
		}
	}
	rank := map[string]int{"agent": 0, "current": 1, "head": 2, "branch": 3, "remote": 4, "forge": 5}
	slices.SortStableFunc(order, func(a, b key) int {
		return cmp.Or(cmp.Compare(rank[a.class], rank[b.class]), cmp.Compare(a.text, b.text))
	})
	out := map[string][]GraphLabel{}
	for _, k := range order {
		if merged[k] {
			continue
		}
		l := GraphLabel{Text: k.text, Class: k.class, Branch: k.branch, ActAt: actAt[k]}
		switch k.class {
		case "current":
			l.Title = "checked out on " + strings.Join(devs[k], ", ")
		case "branch":
			l.Title = "on " + strings.Join(devs[k], ", ")
		case "head":
			l.Title = "detached HEAD on " + strings.Join(devs[k], ", ")
		case "remote":
			l.Title = "remote-tracking, as of the last fetch"
		case "forge":
			l.Title = "on the forge, as of its last sync"
		case "agent":
			l.Title = k.text + " on " + strings.Join(devs[k], ", ")
		}
		if k.class != "remote" && len(devs[k]) > 0 {
			l.Text += " · " + strings.Join(devs[k], ", ")
		}
		out[k.oid] = append(out[k.oid], l)
	}
	return out
}

// graphOpts is what layoutGraph can do without.
type graphOpts struct {
	Squash bool
	Merges []forge.Merge // merged pull requests, to join branches to where they landed
	Main   string        // the default branch, drawn in the first lane
	// Main's tips, on remotes and in local checkouts.
	MainTips, MainLocal []string
}

// linkMerges gives each commit a pull request landed as the pull request's
// last commit as a further parent, where git doesn't already lead there: a
// squash or rebase merge. It labels the branch as merged. The links are
// returned as "child parent" with what to call them.
func linkMerges(commits map[string]*proto.GraphCommit, labels map[string][]GraphLabel, merges []forge.Merge) map[string]string {
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		for stack := []string{from}; len(stack) > 0; {
			oid := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if oid == to {
				return true
			}
			if c := commits[oid]; c != nil && !seen[oid] {
				seen[oid] = true
				stack = append(stack, c.Parents...)
			}
		}
		return false
	}
	out := map[string]string{}
	for _, m := range merges {
		// Neither may lead to the other: that's a real merge, or a loop.
		if commits[m.Landed] == nil || commits[m.HeadOID] == nil || reaches(m.Landed, m.HeadOID) || reaches(m.HeadOID, m.Landed) {
			continue
		}
		c := *commits[m.Landed]
		if len(c.Parents) == 0 {
			continue // the first parent is the line it is on
		}
		c.Parents = append(slices.Clone(c.Parents), m.HeadOID)
		commits[m.Landed] = &c
		out[m.Landed+" "+m.HeadOID] = fmt.Sprintf("#%d from %s", m.Number, m.Head)
		l := GraphLabel{Text: fmt.Sprintf("merged #%d", m.Number), Class: "merged", Title: "landed as " + shortOID(m.Landed)}
		if labels != nil {
			if len(branchNames(labels, commits[m.HeadOID])) == 0 {
				l.Text = m.Head + " · " + l.Text // its branch was deleted
				l.Title = l.Title + ", #" + fmt.Sprint(m.Number)
			}
			labels[m.HeadOID] = append(labels[m.HeadOID], l)
		}
	}
	return out
}

func branchNames(labels map[string][]GraphLabel, c *proto.GraphCommit) []string {
	var out []string
	for _, l := range labels[c.OID] {
		if l.Branch != "" {
			out = append(out, l.Branch)
		}
	}
	return out
}

// mainLine is the default branch's own commits: its newest remote tip (else
// local one), and the first parents from there. Local commits on top of it
// count too.
func mainLine(commits map[string]*proto.GraphCommit, o graphOpts) map[string]bool {
	line := func(tip string) (out []string) {
		for c := commits[tip]; c != nil; c = commits[c.Parents[0]] {
			if out = append(out, c.OID); len(c.Parents) == 0 {
				break
			}
		}
		return out
	}
	newest := func(tips []string) (best []string) {
		for _, t := range tips {
			if commits[t] != nil && (best == nil || commits[t].At > commits[best[0]].At) {
				best = line(t)
			}
		}
		return best
	}
	best := newest(o.MainTips)
	if best == nil {
		best = newest(o.MainLocal)
	}
	for _, t := range o.MainLocal {
		if l := line(t); len(l) > len(best) && slices.Contains(l, best[0]) {
			best = l
		}
	}
	out := map[string]bool{}
	for _, oid := range best {
		out[oid] = true
	}
	return out
}

// layoutGraph joins graphs by SHA, orders the commits newest first with
// every child before its parents, and assigns each a lane.
// wips become rows above their HEADs; commits not reachable from remoteTips
// are marked unpushed.
// At most maxRows commits are drawn, each its own row unless o.Squash is set
// (see squashRuns).
func layoutGraph(graphs [][]proto.GraphCommit, labels map[string][]GraphLabel, wips []wipNode, remoteTips []string, maxRows int, o graphOpts) *Graph {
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
	landed := linkMerges(commits, labels, o.Merges)
	main := mainLine(commits, o)
	order := topoOrder(commits)
	g := &Graph{}
	if len(order) > maxRows {
		order, g.Truncated, g.More = order[:max(maxRows, 1)], true, true
	}
	var folded map[string][]*proto.GraphCommit
	if o.Squash {
		g.Squashed = true
		order, folded = squashRuns(order, func(c *proto.GraphCommit) bool {
			_, wip := wipOf[c.OID]
			return !wip && len(c.Parents) < 2
		}, func(child, c *proto.GraphCommit) bool {
			return len(labels[c.OID]) == 0 && pushed[child.OID] == pushed[c.OID]
		})
	}

	type pending struct {
		r, lane, carrier int
		wip, landed      bool
	}
	type edge struct {
		r1, l1, c, r2, l2 int // r2 < 0: the parent is below the last row
		wip, landed       bool
	}
	var edges []edge
	laneOf := make([]int, 0, len(order))
	var lanes []string // the commit each lane leads down to; "" = free
	waiting := map[string][]pending{}
	// The default branch has the first lane, and its color, to itself.
	pinned := 0
	if len(main) > 0 {
		pinned = 1
		lanes = append(lanes, "")
	}
	color := func(lane int) int {
		if pinned == 1 && lane > 0 {
			return 1 + (lane-1)%(graphColors-1)
		}
		return lane % graphColors
	}
	free := func() int {
		if i := slices.Index(lanes[pinned:], ""); i >= 0 {
			return i + pinned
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
		if main[c.OID] {
			lane = 0
		} else if lane < 0 {
			lane = free()
		}
		// Every lane leading here ends here.
		for i := range lanes {
			if lanes[i] == c.OID {
				lanes[i] = ""
			}
		}
		for _, p := range waiting[c.OID] {
			edges = append(edges, edge{p.r, p.lane, p.carrier, r, lane, p.wip, p.landed})
		}
		laneOf = append(laneOf, lane)
		delete(waiting, c.OID)
		gr := GraphRow{
			OID: c.OID, Short: shortOID(c.OID), At: c.At, Subject: c.Subject,
			Color: color(lane), Merge: len(c.Parents) > 1,
			Labels: labels[c.OID], Folded: folded[c.OID],
		}
		if w, ok := wipOf[c.OID]; ok {
			gr.Wip, gr.Short, gr.Labels, gr.ActAt = true, "", w.Labels, w.At
			g.Wip = true
		} else {
			gr.Unpushed = len(remoteTips) > 0 && !pushed[c.OID]
			if main[c.OID] {
				// Its own name before others' that point there too.
				rank := func(l GraphLabel) int {
					switch {
					case l.Class == "agent":
						return 0
					case l.Branch == o.Main:
						return 1
					}
					return 2
				}
				gr.Labels = slices.Clone(gr.Labels)
				slices.SortStableFunc(gr.Labels, func(a, b GraphLabel) int { return cmp.Compare(rank(a), rank(b)) })
			}
			for _, p := range c.Parents {
				if l := landed[c.OID+" "+p]; l != "" {
					gr.Landed = append(gr.Landed, l)
					g.Landed = true
				}
			}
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
			waiting[p] = append(waiting[p], pending{r, lane, carrier, gr.Wip, landed[c.OID+" "+p] != ""})
		}
		used = max(used, len(lanes))
	}
	// Parents below the last row: their lanes run off the bottom.
	var below []string
	for p := range waiting {
		below = append(below, p)
	}
	slices.Sort(below)
	for _, p := range below {
		for _, w := range waiting[p] {
			edges = append(edges, edge{w.r, w.lane, w.carrier, -1, w.carrier, w.wip, w.landed})
		}
		g.Truncated = true
	}

	// Draw the layout twice: down the page, and left to right.
	n := len(order)
	lanesUsed := max(used, 1)
	v, h := graphAxis{n: n}, graphAxis{n: n, horiz: true}
	for i := range g.Rows {
		g.Rows[i].X, g.Rows[i].Y = v.pt(float64(i), laneOf[i])
		g.Rows[i].HX, g.Rows[i].HY = h.pt(float64(i), laneOf[i])
	}
	for _, e := range edges {
		col := color(e.c)
		g.Edges = append(g.Edges, GraphEdge{D: v.edge(e.r1, e.l1, e.c, e.r2, e.l2), Color: col, Wip: e.wip, Landed: e.landed})
		g.HEdges = append(g.HEdges, GraphEdge{D: h.edge(e.r1, e.l1, e.c, e.r2, e.l2), Color: col, Wip: e.wip, Landed: e.landed})
	}
	g.Width, g.Height = laneX(lanesUsed-1)+graphLaneW, n*graphRowH
	g.HTagY = graphHTop - 8
	g.HWidth, g.HHeight = graphPad*2+n*graphColW+graphHRight, graphHTop+lanesUsed*graphHLaneH+graphHDescH
	g.HDescY = graphHTop + lanesUsed*graphHLaneH + 12
	return g
}

// squashRuns folds each straight run of commits into its newest one, as if
// the branch had been squashed there: what's left is where history splits,
// merges, or a ref points. It only changes the drawing. A run is a chain of
// commits that are each other's only parent and only child, all plain, and
// where joins allows each commit to follow its child. order is newest first;
// folded is the runs of two or more, by the SHA of their newest commit.
func squashRuns(order []*proto.GraphCommit, plain func(*proto.GraphCommit) bool, joins func(child, c *proto.GraphCommit) bool) (out []*proto.GraphCommit, folded map[string][]*proto.GraphCommit) {
	children := map[string]int{}
	byOID := map[string]*proto.GraphCommit{}
	for _, c := range order {
		byOID[c.OID] = c
		for _, p := range slices.Compact(slices.Clone(c.Parents)) {
			children[p]++
		}
	}
	folded = map[string][]*proto.GraphCommit{}
	gone := map[string]bool{}
	for _, top := range order {
		if gone[top.OID] {
			continue
		}
		run := []*proto.GraphCommit{top}
		for c := top; plain(c) && len(c.Parents) == 1; {
			p := byOID[c.Parents[0]]
			if p == nil || children[p.OID] != 1 || !plain(p) || !joins(c, p) {
				break
			}
			gone[p.OID] = true
			run = append(run, p)
			c = p
		}
		if len(run) > 1 {
			folded[top.OID] = run
			sq := *top
			sq.Parents = run[len(run)-1].Parents
			top = &sq
		}
		out = append(out, top)
	}
	return out, folded
}

func laneX(l int) int { return graphPad + l*graphLaneW }

// graphAxis places (row, lane) points: rows down the page from the top
// (vertical), or right to left from the newest on the right (horizontal).
// Rows may be fractional, for curves' control points.
type graphAxis struct {
	n     int // rows
	horiz bool
}

func (a graphAxis) pt(r float64, l int) (int, int) {
	if a.horiz {
		return graphPad + int((float64(a.n-1)-r)*graphColW) + graphColW/2, graphHTop + l*graphHLaneH + graphHLaneH/2
	}
	return laneX(l), int(r*graphRowH) + graphRowH/2
}

func (a graphAxis) at(b *strings.Builder, cmd string, pts ...[2]float64) {
	b.WriteString(cmd)
	for i, p := range pts {
		x, y := a.pt(p[0], int(p[1]))
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(b, "%d %d", x, y)
	}
}

// edge draws a child (r1, l1) → parent (r2, l2) edge that runs along lane
// c in between; r2 < 0 runs it off the end of the graph.
func (a graphAxis) edge(r1, l1, c, r2, l2 int) string {
	p := func(r float64, l int) [2]float64 { return [2]float64{r, float64(l)} }
	R1, R2 := float64(r1), float64(r2)
	off := r2 < 0
	if off {
		R2 = float64(a.n) - 0.5 // the graph's end
	}
	var b strings.Builder
	a.at(&b, "M", p(R1, l1))
	switch {
	case !off && r2 == r1+1 && l1 == l2:
		a.at(&b, "L", p(R2, l2))
	case !off && r2 == r1+1:
		a.at(&b, "C", p(R1+0.5, l1), p(R2-0.5, l2), p(R2, l2))
	default:
		if c != l1 {
			next := min(R1+1, R2)
			a.at(&b, "C", p(R1+0.5, l1), p(R1+0.5, c), p(next, c))
		}
		if off || c == l2 {
			a.at(&b, "L", p(R2, c))
		} else {
			a.at(&b, "L", p(R2-1, c))
			a.at(&b, "C", p(R2-0.5, c), p(R2-0.5, l2), p(R2, l2))
		}
	}
	return b.String()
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
