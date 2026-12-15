package server

import (
	"net/http"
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
}

type forgeAgentBranch struct {
	RepoID   int64
	RepoName string
	Forge    string
	Branch   string
	Tool     string
	URL      string
}

type agentsData struct {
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
	names := map[int64]string{}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name FROM repos`)
	if err != nil {
		s.fail(w, err)
		return
	}
	for rows.Next() {
		var id int64
		var n string
		_ = rows.Scan(&id, &n)
		names[id] = n
	}
	rows.Close()

	d := agentsData{Tools: map[string]int{}}
	active := time.Now().Add(-2 * time.Hour).Unix()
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
		row := agentRow{Checkout: c, RepoName: names[c.RepoID]}
		d.Tools[c.AgentTool]++
		d.Total++
		sev := c.Severity()
		switch {
		case sev >= SevWarn || c.Status != "live":
			d.NeedsYou = append(d.NeedsYou, row)
		case c.LastAct >= active:
			d.Active = append(d.Active, row)
		case sev == SevClean && c.Kind == string(proto.KindLinkedWorktree):
			d.Done = append(d.Done, row)
		default:
			d.Idle = append(d.Idle, row)
		}
	}
	for _, l := range [][]agentRow{d.NeedsYou, d.Active, d.Idle, d.Done} {
		sort.SliceStable(l, func(i, j int) bool { return l[i].LastAct > l[j].LastAct })
	}

	// Forge-side agent branches nobody has checked out locally.
	frows, err := s.DB.QueryContext(ctx, `SELECT COALESCE(fr.repo_id, 0), fr.full_name, a.host, fr.html_url, fb.name
		FROM forge_branches fb JOIN forge_repos fr ON fr.id = fb.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.archived = 0 ORDER BY fr.full_name, fb.name`)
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
			fb.RepoName = names[fb.RepoID]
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
