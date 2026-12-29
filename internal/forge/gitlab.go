package forge

import (
	"context"
	"net/url"
)

// GitLab (gitlab.com or self-managed), API v4.
type GitLab struct{ c *client }

func (g *GitLab) Kind() string { return "gitlab" }

func (g *GitLab) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Username string `json:"username"`
	}
	_, err := g.c.get(ctx, "/user", &u)
	return u.Username, err
}

type glProject struct {
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
	HTTPURL           string `json:"http_url_to_repo"`
	SSHURL            string `json:"ssh_url_to_repo"`
	DefaultBranch     string `json:"default_branch"`
	Description       string `json:"description"`
	Visibility        string `json:"visibility"`
	Archived          bool   `json:"archived"`
	ForkedFrom        *struct {
		ID int `json:"id"`
	} `json:"forked_from_project"`
	Mirror         bool   `json:"mirror"`
	ImportURL      string `json:"import_url"`
	LastActivityAt string `json:"last_activity_at"`
}

// ListRepos returns projects the user is a member of.
func (g *GitLab) ListRepos(ctx context.Context) ([]Repo, error) {
	next := "/projects?membership=true&per_page=100&order_by=last_activity_at&simple=false"
	var out []Repo
	for next != "" {
		var page []glProject
		h, err := g.c.get(ctx, next, &page)
		if err != nil {
			return nil, err
		}
		for _, p := range page {
			r := Repo{
				FullName: p.PathWithNamespace, HTMLURL: p.WebURL, CloneURL: p.HTTPURL, SSHURL: p.SSHURL,
				DefaultBranch: p.DefaultBranch, Description: p.Description, Private: p.Visibility != "public",
				Archived: p.Archived, Fork: p.ForkedFrom != nil, Mirror: p.Mirror, PushedAt: parseTime(p.LastActivityAt), OpenPulls: -1, OpenIssues: -1, // its count leaves out confidential ones
			}
			if p.Mirror {
				r.OriginalURL = p.ImportURL
			}
			out = append(out, r)
		}
		next = ""
		if m := linkNext.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return out, nil
}

func projectPath(fullName string) string { return "/projects/" + url.PathEscape(fullName) }

func (g *GitLab) ListBranches(ctx context.Context, fullName string) ([]Branch, error) {
	next := projectPath(fullName) + "/repository/branches?per_page=100"
	var out []Branch
	for next != "" {
		var page []struct {
			Name   string `json:"name"`
			Commit struct {
				ID string `json:"id"`
			} `json:"commit"`
		}
		h, err := g.c.get(ctx, next, &page)
		if err != nil {
			return nil, err
		}
		for _, b := range page {
			out = append(out, Branch{Name: b.Name, OID: b.Commit.ID})
		}
		next = ""
		if m := linkNext.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return out, nil
}

// Compare uses two compare calls (GitLab lists commits in one direction).
func (g *GitLab) Compare(ctx context.Context, fullName, base, head string) (Comparison, error) {
	count := func(from, to string) (int, error) {
		var r struct {
			Commits []struct{} `json:"commits"`
		}
		q := url.Values{"from": {from}, "to": {to}, "straight": {"false"}}
		_, err := g.c.get(ctx, projectPath(fullName)+"/repository/compare?"+q.Encode(), &r)
		return len(r.Commits), err
	}
	ahead, err := count(base, head)
	if err != nil {
		return Comparison{}, err
	}
	behind, err := count(head, base)
	if err != nil {
		return Comparison{}, err
	}
	return Comparison{Ahead: ahead, Behind: behind}, nil
}
