package forge

import (
	"context"
	"net/url"
	"regexp"
)

type GitHub struct{ c *client }

func (g *GitHub) Kind() string { return "github" }

func (g *GitHub) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	_, err := g.c.get(ctx, "/user", &u)
	return u.Login, err
}

var linkNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

type ghRepo struct {
	FullName      string `json:"full_name"`
	HTMLURL       string `json:"html_url"`
	CloneURL      string `json:"clone_url"`
	SSHURL        string `json:"ssh_url"`
	DefaultBranch string `json:"default_branch"`
	Description   string `json:"description"`
	Private       bool   `json:"private"`
	Archived      bool   `json:"archived"`
	Fork          bool   `json:"fork"`
	PushedAt      string `json:"pushed_at"`
	OpenIssues    int    `json:"open_issues_count"`
}

// ListRepos returns repos the user owns, can access through orgs, or was
// added to as a collaborator (the only way into another person's repo).
func (g *GitHub) ListRepos(ctx context.Context) ([]Repo, error) {
	next := "/user/repos?per_page=100&affiliation=owner,organization_member,collaborator&sort=pushed"
	var out []Repo
	for next != "" {
		var page []ghRepo
		h, err := g.c.get(ctx, next, &page)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			out = append(out, Repo{
				FullName: r.FullName, HTMLURL: r.HTMLURL, CloneURL: r.CloneURL, SSHURL: r.SSHURL,
				DefaultBranch: r.DefaultBranch, Description: r.Description, Private: r.Private,
				Archived: r.Archived, Fork: r.Fork, PushedAt: parseTime(r.PushedAt), OpenPulls: r.OpenIssues, OpenIssues: r.OpenIssues,
			})
		}
		next = ""
		if m := linkNext.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return out, nil
}

func (g *GitHub) ListBranches(ctx context.Context, fullName string) ([]Branch, error) {
	next := "/repos/" + fullName + "/branches?per_page=100"
	var out []Branch
	for next != "" {
		var page []struct {
			Name   string `json:"name"`
			Commit struct {
				SHA string `json:"sha"`
			} `json:"commit"`
		}
		h, err := g.c.get(ctx, next, &page)
		if err != nil {
			return nil, err
		}
		for _, b := range page {
			out = append(out, Branch{Name: b.Name, OID: b.Commit.SHA})
		}
		next = ""
		if m := linkNext.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return out, nil
}

func (g *GitHub) Compare(ctx context.Context, fullName, base, head string) (Comparison, error) {
	var r struct {
		AheadBy  int `json:"ahead_by"`
		BehindBy int `json:"behind_by"`
	}
	_, err := g.c.get(ctx, "/repos/"+fullName+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)+"?per_page=1", &r)
	if err != nil {
		return Comparison{}, err
	}
	return Comparison{Ahead: r.AheadBy, Behind: r.BehindBy}, nil
}
