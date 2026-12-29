package forge

import (
	"context"
	"errors"
	"net/http"
)

// Issue is an open issue. Pull requests are never in the list, though
// GitHub and Gitea count them as issues.
type Issue struct {
	Number    int
	Title     string
	URL       string
	Author    string
	Assignees []string
	Labels    []string
	Milestone string
	Comments  int
	CreatedAt int64
	UpdatedAt int64
}

// issueJSON is what GitHub and Gitea have in common.
type issueJSON struct {
	Number    int     `json:"number"`
	Title     string  `json:"title"`
	HTMLURL   string  `json:"html_url"`
	User      login   `json:"user"`
	Assignees []login `json:"assignees"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Milestone *struct {
		Title string `json:"title"`
	} `json:"milestone"`
	Comments    int       `json:"comments"`
	PullRequest *struct{} `json:"pull_request"` // set when it is one
	CreatedAt   string    `json:"created_at"`
	UpdatedAt   string    `json:"updated_at"`
}

func issuesOf(js []issueJSON) []Issue {
	var out []Issue
	for _, j := range js {
		if j.PullRequest != nil {
			continue
		}
		i := Issue{Number: j.Number, Title: j.Title, URL: j.HTMLURL, Author: j.User.Login, Comments: j.Comments,
			CreatedAt: parseTime(j.CreatedAt), UpdatedAt: parseTime(j.UpdatedAt)}
		for _, a := range j.Assignees {
			i.Assignees = append(i.Assignees, a.Login)
		}
		for _, l := range j.Labels {
			i.Labels = append(i.Labels, l.Name)
		}
		if j.Milestone != nil {
			i.Milestone = j.Milestone.Title
		}
		out = append(out, i)
	}
	return out
}

func (g *GitHub) ListIssues(ctx context.Context, fullName string) ([]Issue, error) {
	js, err := linked[issueJSON](ctx, g.c, "/repos/"+fullName+"/issues?state=open&per_page=100")
	var e *APIError
	if errors.As(err, &e) && e.Status == http.StatusGone {
		return nil, nil // issues are turned off for the repo
	}
	if err != nil {
		return nil, err
	}
	return issuesOf(js), nil
}

func (g *Gitea) ListIssues(ctx context.Context, fullName string) ([]Issue, error) {
	js, err := pages[issueJSON](ctx, g.c, "/repos/"+fullName+"/issues?state=open&type=issues")
	if err != nil {
		return nil, err
	}
	return issuesOf(js), nil
}

func (g *GitLab) ListIssues(ctx context.Context, fullName string) ([]Issue, error) {
	type user struct {
		Username string `json:"username"`
	}
	js, err := linked[struct {
		IID       int      `json:"iid"`
		Title     string   `json:"title"`
		WebURL    string   `json:"web_url"`
		Author    user     `json:"author"`
		Assignees []user   `json:"assignees"`
		Labels    []string `json:"labels"`
		Milestone *struct {
			Title string `json:"title"`
		} `json:"milestone"`
		Notes     int    `json:"user_notes_count"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}](ctx, g.c, projectPath(fullName)+"/issues?state=opened&per_page=100")
	if Forbidden(err) {
		return nil, nil // issues are turned off for the project
	}
	if err != nil {
		return nil, err
	}
	var out []Issue
	for _, j := range js {
		i := Issue{Number: j.IID, Title: j.Title, URL: j.WebURL, Author: j.Author.Username, Labels: j.Labels, Comments: j.Notes,
			CreatedAt: parseTime(j.CreatedAt), UpdatedAt: parseTime(j.UpdatedAt)}
		for _, a := range j.Assignees {
			i.Assignees = append(i.Assignees, a.Username)
		}
		if j.Milestone != nil {
			i.Milestone = j.Milestone.Title
		}
		out = append(out, i)
	}
	return out, nil
}

// A plain git server has no issues.
func (g *GitHTTP) ListIssues(context.Context, string) ([]Issue, error) { return nil, nil }
