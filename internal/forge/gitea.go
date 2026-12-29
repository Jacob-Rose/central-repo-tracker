package forge

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Gitea also covers Forgejo (API-compatible).
type Gitea struct{ c *client }

func (g *Gitea) Kind() string { return "gitea" }

const giteaPage = 50

func (g *Gitea) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	_, err := g.c.get(ctx, "/user", &u)
	return u.Login, err
}

type giteaRepo struct {
	FullName       string `json:"full_name"`
	HTMLURL        string `json:"html_url"`
	CloneURL       string `json:"clone_url"`
	SSHURL         string `json:"ssh_url"`
	DefaultBranch  string `json:"default_branch"`
	Description    string `json:"description"`
	Private        bool   `json:"private"`
	Archived       bool   `json:"archived"`
	Fork           bool   `json:"fork"`
	Mirror         bool   `json:"mirror"`
	OriginalURL    string `json:"original_url"`
	MirrorInterval string `json:"mirror_interval"`
	UpdatedAt      string `json:"updated_at"`
	Empty          bool   `json:"empty"`
	OpenPulls      int    `json:"open_pr_counter"`
	OpenIssues     int    `json:"open_issues_count"`
}

// ListRepos returns the user's own repos plus repos of orgs they belong to.
func (g *Gitea) ListRepos(ctx context.Context) ([]Repo, error) {
	seen := map[string]bool{}
	var out []Repo
	add := func(rs []giteaRepo) {
		for _, r := range rs {
			if seen[r.FullName] {
				continue
			}
			seen[r.FullName] = true
			repo := Repo{
				FullName: r.FullName, HTMLURL: r.HTMLURL, CloneURL: r.CloneURL, SSHURL: r.SSHURL,
				DefaultBranch: r.DefaultBranch, Description: r.Description, Private: r.Private,
				Archived: r.Archived, Fork: r.Fork, Mirror: r.Mirror, OriginalURL: r.OriginalURL, PushedAt: parseTime(r.UpdatedAt), OpenPulls: r.OpenPulls, OpenIssues: r.OpenIssues,
			}
			if r.Mirror {
				repo.MirrorInterval, _ = time.ParseDuration(r.MirrorInterval)
			}
			out = append(out, repo)
		}
	}
	own, err := pages[giteaRepo](ctx, g.c, "/user/repos")
	if err != nil {
		return nil, err
	}
	add(own)
	orgs, err := pages[struct {
		Username string `json:"username"`
	}](ctx, g.c, "/user/orgs")
	if err != nil {
		return nil, err
	}
	for _, o := range orgs {
		rs, err := pages[giteaRepo](ctx, g.c, "/orgs/"+url.PathEscape(o.Username)+"/repos")
		if err != nil {
			return nil, err
		}
		add(rs)
	}
	return out, nil
}

func pages[T any](ctx context.Context, c *client, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for p := 1; p < 1000; p++ {
		var page []T
		if _, err := c.get(ctx, fmt.Sprintf("%s%slimit=%d&page=%d", path, sep, giteaPage, p), &page); err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < giteaPage {
			break
		}
	}
	return all, nil
}

func (g *Gitea) ListBranches(ctx context.Context, fullName string) ([]Branch, error) {
	bs, err := pages[struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}](ctx, g.c, "/repos/"+fullName+"/branches")
	if err != nil {
		return nil, err
	}
	out := make([]Branch, 0, len(bs))
	for _, b := range bs {
		out = append(out, Branch{Name: b.Name, OID: b.Commit.ID})
	}
	return out, nil
}

// Compare uses /compare/{base}...{head}, whose total_commits counts commits in
// head not in base; the reverse call gives the other direction.
func (g *Gitea) Compare(ctx context.Context, fullName, base, head string) (Comparison, error) {
	count := func(b, h string) (int, error) {
		var r struct {
			TotalCommits int `json:"total_commits"`
		}
		_, err := g.c.get(ctx, "/repos/"+fullName+"/compare/"+url.PathEscape(b)+"..."+url.PathEscape(h)+"?files=false&verification=false", &r)
		return r.TotalCommits, err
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
