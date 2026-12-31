package server

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The Agent work view: every checkout a coding agent is (or was) working in,
// bucketed by what you need to do about it, plus agent branches that only
// exist on a forge (pushed from a cloud agent or a machine without rt).

type agentRow struct {
	*Checkout
	RepoName string
	RepoSlug string
}

type forgeAgentBranch struct {
	RepoID   int64
	RepoName string
	RepoSlug string
	Forge    string
	Branch   string
	Tool     string
	URL      string
}

// agentGraph is the commit graph of a repo with agents at work.
type agentGraph struct {
	RepoName, RepoSlug string
	Agents             []GraphAgent
	Graph              *Graph
}

const (
	agentActiveFor = 2 * time.Hour
	agentGraphs    = 12 // repos with a graph on the page
	agentGraphRows = 40
)

type agentsData struct {
	Graphs                       []agentGraph
	MoreGraphs                   int
	NeedsYou, Active, Idle, Done []agentRow
	ForgeOnly                    []forgeAgentBranch
	Tools                        map[string]int
	Total                        int
}

func (s *Server) agentsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cos, err := s.loadCheckouts(ctx, 0, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	if cos, err = s.withShared(ctx, 0, cos); err != nil {
		s.fail(w, err)
		return
	}
	names, err := s.repoLabels(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}

	if err := s.markMerged(ctx, cos); err != nil {
		s.fail(w, err)
		return
	}

	d := agentsData{Tools: map[string]int{}}
	now := time.Now()
	active := now.Add(-agentActiveFor).Unix()
	localBranches := map[int64]map[string]bool{} // repo → branches present on some device
	for _, c := range cos {
		set := localBranches[c.RepoID]
		if set == nil {
			set = map[string]bool{}
			localBranches[c.RepoID] = set
		}
		set[c.Branch] = true
		for _, b := range c.Refs {
			set[b.Name] = true
		}
		if c.AgentTool == "" {
			continue
		}
		row := agentRow{Checkout: c, RepoName: names[c.RepoID].Name, RepoSlug: names[c.RepoID].Slug}
		d.Tools[c.AgentTool]++
		d.Total++
		sev := c.Severity()
		switch {
		case c.finished(now) != "":
			d.Done = append(d.Done, row)
		case sev >= SevWarn || c.Status != "live":
			d.NeedsYou = append(d.NeedsYou, row)
		case c.LastAct >= active:
			d.Active = append(d.Active, row)
		case c.Other && sev == SevClean && c.Kind == string(proto.KindLinkedWorktree):
			d.Done = append(d.Done, row)
		default:
			d.Idle = append(d.Idle, row)
		}
	}
	d.Graphs, d.MoreGraphs = s.agentGraphs(ctx, cos, names, active)
	for _, l := range [][]agentRow{d.NeedsYou, d.Active, d.Idle, d.Done} {
		sort.SliceStable(l, func(i, j int) bool { return l[i].LastAct > l[j].LastAct })
	}

	// Forge-side agent branches nobody has checked out locally.
	own, args := scope(ctx, ownForge)
	frows, err := s.DB.QueryContext(ctx, `SELECT COALESCE(fr.repo_id, 0), fr.full_name, a.host, fr.html_url, fb.name
		FROM forge_branches fb JOIN forge_repos fr ON fr.id = fb.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.archived = 0`+own+` ORDER BY fr.full_name, fb.name`, args...)
	if err == nil {
		seen := map[string]bool{}
		for frows.Next() {
			var fb forgeAgentBranch
			var full, html string
			_ = frows.Scan(&fb.RepoID, &full, &fb.Forge, &html, &fb.Branch)
			fb.Tool = proto.AgentForBranch(fb.Branch)
			if fb.Tool == "" || localBranches[fb.RepoID][fb.Branch] || seen[full+"\x00"+fb.Branch] {
				continue
			}
			seen[full+"\x00"+fb.Branch] = true // mirrors list the same branch twice
			fb.RepoName, fb.RepoSlug = names[fb.RepoID].Name, names[fb.RepoID].Slug
			if fb.RepoName == "" {
				fb.RepoName = full
			}
			fb.Forge += "/" + full
			fb.URL = html + "/tree/" + fb.Branch
			d.ForgeOnly = append(d.ForgeOnly, fb)
		}
		frows.Close()
	}
	s.render(w, r, "agents", "Agent work", d)
}

// agentGraphs draws the repos with an agent active since then, the most
// recent first, and says how many it left out. It never reads from a forge.
func (s *Server) agentGraphs(ctx context.Context, cos []*Checkout, names map[int64]repoLabel, since int64) ([]agentGraph, int) {
	byRepo := map[int64][]*Checkout{}
	last := map[int64]int64{}
	for _, c := range cos {
		byRepo[c.RepoID] = append(byRepo[c.RepoID], c)
		if c.Snap.Agent != nil && c.LastAct >= since {
			last[c.RepoID] = max(last[c.RepoID], c.LastAct)
		}
	}
	ids := slices.Collect(maps.Keys(last))
	slices.SortFunc(ids, func(a, b int64) int { return cmp.Or(cmp.Compare(last[b], last[a]), cmp.Compare(a, b)) })
	more := max(0, len(ids)-agentGraphs)
	var out []agentGraph
	for _, id := range ids[:len(ids)-more] {
		g, err := s.repoGraph(ctx, id, byRepo[id], agentGraphRows, false, false)
		if err != nil {
			s.Log.Warn("agent graph", "repo", id, "err", err)
		}
		as := slices.DeleteFunc(repoAgents(byRepo[id]), func(a GraphAgent) bool { return a.LastAct < since })
		out = append(out, agentGraph{RepoName: names[id].Name, RepoSlug: names[id].Slug, Agents: as, Graph: g})
	}
	return out, more
}
