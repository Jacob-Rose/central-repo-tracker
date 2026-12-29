package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
)

// Open issues of the tracked repos, read from the forges like pull requests
// (pulls.go) and shown to the same people.

// --- sync ---

func hasIssues(ctx context.Context, tx *sql.Tx, frID int64) bool {
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM forge_repos r WHERE id = ? AND (issues_error != ''
		OR EXISTS (SELECT 1 FROM forge_issues i WHERE i.forge_repo_id = r.id))`, frID).Scan(&one) == nil
}

// refreshIssues replaces what is stored of a repo's open issues.
func (s *Server) refreshIssues(ctx context.Context, f forge.Forge, frID int64, fullName string) error {
	is, err := f.ListIssues(ctx, fullName)
	problem := ""
	switch {
	case forge.Forbidden(err):
		problem = "the token may not read issues"
	case err != nil && !errors.Is(err, forge.ErrNotFound): // not found: turned off
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM forge_issues WHERE forge_repo_id = ?`, frID); err != nil {
		return err
	}
	for _, i := range is {
		assignees, _ := json.Marshal(i.Assignees)
		labels, _ := json.Marshal(i.Labels)
		// One that moves between pages while they are read is listed twice.
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO forge_issues (forge_repo_id, number, title, url, author, assignees, labels,
			milestone, comments, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			frID, i.Number, i.Title, i.URL, i.Author, string(assignees), string(labels),
			i.Milestone, i.Comments, i.CreatedAt, i.UpdatedAt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forge_repos SET issues_error = ? WHERE id = ?`, problem, frID); err != nil {
		return err
	}
	return tx.Commit()
}

// refreshIssuesOf does so for forge repos a webhook named.
func (s *Server) refreshIssuesOf(ctx context.Context, ids []int64) {
	s.refreshHooked(ctx, "issues", ids, func(ctx context.Context, f forge.Forge, id int64, name string, _ int64) error {
		return s.refreshIssues(ctx, f, id, name)
	})
}

// --- page ---

type issueRow struct {
	forge.Issue
	RepoID             int64
	RepoName, RepoSlug string // RepoSlug "" when the tracker has no page for it
	Host               string
	ForMe              bool // assigned to the viewer
	ByMe               bool
	mine               bool // in a repo of the viewer's own
}

func (i *issueRow) matches(q string) bool {
	return slices.ContainsFunc(slices.Concat([]string{i.Title, i.RepoName, i.Author, i.Milestone}, i.Labels, i.Assignees),
		func(s string) bool { return strings.Contains(strings.ToLower(s), q) })
}

// loadIssues lists the open issues the viewer sees, the last updated first,
// by the same rules as loadPulls.
func (s *Server) loadIssues(ctx context.Context) ([]*issueRow, error) {
	uid, personal, me, err := s.forgeLogins(ctx)
	if err != nil {
		return nil, err
	}
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT i.number, i.title, i.url, i.author, i.assignees, i.labels, i.milestone, i.comments,
			i.created_at, i.updated_at, COALESCE(fr.repo_id, 0), fr.full_name, a.host, `+ownRepoSQL+`
		FROM forge_issues i JOIN forge_repos fr ON fr.id = i.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		LEFT JOIN repos r ON r.id = fr.repo_id
		WHERE fr.archived = 0 AND COALESCE(r.archived_at, 0) = 0`+own, append([]any{uid, uid}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byURL := map[string]*issueRow{}
	var all []*issueRow
	for rows.Next() {
		i := &issueRow{}
		var assignees, labels string
		if err := rows.Scan(&i.Number, &i.Title, &i.URL, &i.Author, &assignees, &labels, &i.Milestone, &i.Comments,
			&i.CreatedAt, &i.UpdatedAt, &i.RepoID, &i.RepoName, &i.Host, &i.mine); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(assignees), &i.Assignees)
		_ = json.Unmarshal([]byte(labels), &i.Labels)
		is := func(name string) bool { return me[loginKey(i.Host, name)] }
		i.ByMe = is(i.Author)
		i.ForMe = slices.ContainsFunc(i.Assignees, is)
		// Two people's accounts can list the same one; keep the newer.
		if o := byURL[i.URL]; o != nil {
			i.mine = i.mine || o.mine
			o.mine = i.mine
			if i.UpdatedAt > o.UpdatedAt {
				*o = *i
			}
			continue
		}
		byURL[i.URL] = i
		all = append(all, i)
	}
	if personal {
		all = slices.DeleteFunc(all, func(i *issueRow) bool { return !i.mine && !i.ByMe && !i.ForMe })
	}
	slices.SortFunc(all, func(a, b *issueRow) int {
		return cmp.Or(cmp.Compare(b.UpdatedAt, a.UpdatedAt), cmp.Compare(a.URL, b.URL))
	})
	return all, rows.Err()
}

// issuesShown is how many rows a group on the page has at most.
const issuesShown = 200

type issueGroup struct {
	Title string
	Total int
	Rows  []*issueRow // the first issuesShown
}

type issuesData struct {
	Groups   []issueGroup
	Any      bool // there are some, whatever the filters
	Query    string
	Repo     string      // slug ("" = all)
	Accounts int         // forge accounts that can have issues
	Blocked  []string    // hosts with a token that can't read them
	Repos    []repoLabel // with issues, to pick from
}

func (s *Server) issuesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	is, err := s.loadIssues(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	names, err := s.repoLabels(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	d := issuesData{Any: len(is) > 0, Query: strings.TrimSpace(r.URL.Query().Get("q")), Repo: r.URL.Query().Get("repo")}
	q := strings.ToLower(d.Query)
	seen := map[int64]bool{}
	var forMe, byMe, others []*issueRow
	for _, i := range is {
		if l, ok := names[i.RepoID]; ok {
			i.RepoName, i.RepoSlug = l.Name, l.Slug
			if !seen[i.RepoID] {
				seen[i.RepoID] = true
				d.Repos = append(d.Repos, l)
			}
		}
		if d.Repo != "" && i.RepoSlug != d.Repo || q != "" && !i.matches(q) {
			continue
		}
		switch {
		case i.ForMe:
			forMe = append(forMe, i)
		case i.ByMe:
			byMe = append(byMe, i)
		default:
			others = append(others, i)
		}
	}
	slices.SortFunc(d.Repos, func(a, b repoLabel) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.Slug, b.Slug))
	})
	for _, g := range []issueGroup{{Title: "Assigned to you", Rows: forMe}, {Title: "Opened by you", Rows: byMe}, {Title: "Other open issues", Rows: others}} {
		if g.Total = len(g.Rows); g.Total > 0 {
			g.Rows = g.Rows[:min(g.Total, issuesShown)]
			d.Groups = append(d.Groups, g)
		}
	}
	if d.Accounts, d.Blocked, err = s.forgesReading(ctx, "issues_error"); err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "issues", "Issues", d)
}
