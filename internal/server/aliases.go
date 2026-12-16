package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// Host aliases: other names for a connected forge's server. The forge's own
// URLs give some; the user adds others, or accepts one the server suggests
// because a remote on an unknown host carries the same owner/name as a forge
// repo and the same commits. Suggestions are never applied on their own:
// mirrors on a different server look exactly the same.

type ForgeAlias struct {
	Host   string
	Source string // api|user
}

// AliasSuggestion proposes that Host is another name for an account's server.
type AliasSuggestion struct {
	AccountID   int64
	AccountHost string
	Kind        string
	Host        string
	Evidence    []string // "jmux: main 37e079f on laptop's nas"
}

func (s *Server) forgeAliases(ctx context.Context) (map[int64][]ForgeAlias, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT account_id, host, source FROM forge_host_aliases ORDER BY source DESC, host`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]ForgeAlias{}
	for rows.Next() {
		var id int64
		var a ForgeAlias
		if err := rows.Scan(&id, &a.Host, &a.Source); err != nil {
			return nil, err
		}
		out[id] = append(out[id], a)
	}
	return out, rows.Err()
}

// aliasSuggestions finds remotes on hosts no forge claims whose path names a
// forge repo and whose tips (as the device last fetched them) match it.
func (s *Server) aliasSuggestions(ctx context.Context) ([]AliasSuggestion, error) {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil || len(ix.repos) == 0 {
		return nil, err
	}
	rejected := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT account_id, host FROM forge_alias_rejections`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var h string
		if rows.Scan(&id, &h) == nil {
			rejected[fmt.Sprintf("%d/%s", id, h)] = true
		}
	}
	rows.Close()
	cos, err := s.loadCheckouts(ctx, 0, false)
	if err != nil {
		return nil, err
	}
	byName := map[string][]*forgeRef{} // lowercase full name
	for _, f := range ix.repos {
		k := strings.ToLower(f.fullName)
		byName[k] = append(byName[k], f)
	}
	branches := map[int64]map[string]string{}
	idx := map[string]*AliasSuggestion{}
	var out []*AliasSuggestion
	for _, c := range cos {
		if c.Kind == "linked-worktree" {
			continue
		}
		for _, ri := range c.Remotes {
			if ri.URL == "" {
				continue
			}
			if _, fr := ix.Resolve(ri.URL); fr != nil {
				continue
			}
			host, p, ok := strings.Cut(ri.URL, "/")
			if !ok || ix.knownHost(host) || ix.ciHost[host] || isLoopback(host) {
				continue
			}
			heads := ri.Heads
			if heads == nil {
				heads = map[string]string{}
				for _, b := range c.Refs {
					for _, on := range b.OnRemotes {
						if on.Remote == ri.Name && on.Ahead == 0 && on.Behind == 0 {
							heads[b.Name] = b.OID
						}
					}
				}
			}
			for _, fr := range byName[strings.ToLower(p)] {
				if fr.kind == "git" && fr.fullName != p {
					continue
				}
				key := fmt.Sprintf("%d/%s", fr.account, host)
				if rejected[key] {
					continue
				}
				bs, ok := branches[fr.id]
				if !ok {
					bs = s.forgeBranches(ctx, []*forgeRef{fr})[fr.id]
					branches[fr.id] = bs
				}
				var match string
				for b, oid := range heads {
					if bs[b] == oid && (match == "" || b == fr.defaultBranch) {
						match = b
					}
				}
				if match == "" {
					continue
				}
				sg := idx[key]
				if sg == nil {
					sg = &AliasSuggestion{AccountID: fr.account, AccountHost: ix.accHost[fr.account], Kind: ix.accKind[fr.account], Host: host}
					idx[key] = sg
					out = append(out, sg)
				}
				ev := fmt.Sprintf("%s: %s %s on %s's %s", fr.fullName, match, shortOID(heads[match]), c.DeviceName, ri.Name)
				if !containsStr(sg.Evidence, ev) && len(sg.Evidence) < 5 {
					sg.Evidence = append(sg.Evidence, ev)
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].Evidence) > len(out[j].Evidence) })
	res := make([]AliasSuggestion, len(out))
	for i, sg := range out {
		res[i] = *sg
	}
	return res, nil
}

func (s *Server) addAlias(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	h := hostOfURL(r.FormValue("host"))
	if h == "" {
		http.Redirect(w, r, "/forges?error="+url.QueryEscape("Enter a host name or address (not localhost)."), http.StatusSeeOther)
		return
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO forge_host_aliases (account_id, host, source) VALUES (?, ?, 'user')
		ON CONFLICT(account_id, host) DO UPDATE SET source = 'user'`, r.PathValue("id"), h); err != nil {
		s.fail(w, err)
		return
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM forge_alias_rejections WHERE account_id = ? AND host = ?`, r.PathValue("id"), h)
	s.Changed()
	http.Redirect(w, r, "/forges?flash="+url.QueryEscape(h+" added. Devices' remotes on it join the forge's repos as they next report."), http.StatusSeeOther)
}

func (s *Server) deleteAlias(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM forge_host_aliases WHERE account_id = ? AND host = ? AND source = 'user'`,
		r.PathValue("id"), r.FormValue("host")); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/forges?flash=Removed", http.StatusSeeOther)
}

func (s *Server) rejectAlias(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO forge_alias_rejections (account_id, host) VALUES (?, ?)`,
		r.PathValue("id"), r.FormValue("host")); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/forges?flash=Dismissed", http.StatusSeeOther)
}
