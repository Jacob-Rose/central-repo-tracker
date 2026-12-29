package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Pull is an open pull request (GitLab: merge request).
type Pull struct {
	Number    int
	Title     string
	URL       string
	Author    string
	Head      string // branch
	Base      string
	Fork      bool // the branch is in another repo
	Draft     bool
	Reviewers []string // asked and not answered yet; a team as "team:name"
	Review    string   // what the reviews add up to: see FillReview
	CreatedAt int64
	UpdatedAt int64
}

// What the reviews of a pull request add up to.
const (
	ReviewNone     = ""
	ReviewApproved = "approved"
	ReviewChanges  = "changes" // someone asked for changes
)

// review is one submitted review, oldest first in a list.
type review struct {
	by, state string // state: approved | changes | dismissed, else ignored
}

// decide takes each reviewer's last word. Someone asked to look again
// no longer counts, whatever they said before.
func decide(rs []review, waiting []string) string {
	last := map[string]string{}
	for _, r := range rs {
		switch r.state {
		case ReviewApproved, ReviewChanges, "dismissed":
			last[strings.ToLower(r.by)] = r.state
		}
	}
	for _, w := range waiting {
		delete(last, strings.ToLower(w))
	}
	out := ReviewNone
	for _, st := range last {
		if st == ReviewChanges {
			return ReviewChanges
		}
		if st == ReviewApproved {
			out = ReviewApproved
		}
	}
	return out
}

// Forbidden reports whether the forge refused because of what the token may
// do, as opposed to a rate limit.
func Forbidden(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusForbidden && !strings.Contains(strings.ToLower(e.Body), "rate limit")
}

type login struct {
	Login string `json:"login"`
}

// pullJSON is what GitHub and Gitea have in common.
type pullJSON struct {
	Number             int     `json:"number"`
	Title              string  `json:"title"`
	HTMLURL            string  `json:"html_url"`
	Draft              bool    `json:"draft"`
	User               login   `json:"user"`
	RequestedReviewers []login `json:"requested_reviewers"`
	RequestedTeams     []struct {
		Name string `json:"name"`
	} `json:"requested_teams"` // GitHub
	RequestedReviewersTeams []struct {
		Name string `json:"name"`
	} `json:"requested_reviewers_teams"` // Gitea
	Head      pullRef `json:"head"`
	Base      pullRef `json:"base"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

type pullRef struct {
	Ref  string `json:"ref"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"` // null when a fork was deleted
}

func (p *pullJSON) pull(fullName string) Pull {
	out := Pull{Number: p.Number, Title: p.Title, URL: p.HTMLURL, Author: p.User.Login, Head: p.Head.Ref, Base: p.Base.Ref,
		Fork: p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, fullName), Draft: p.Draft,
		CreatedAt: parseTime(p.CreatedAt), UpdatedAt: parseTime(p.UpdatedAt)}
	for _, r := range p.RequestedReviewers {
		out.Reviewers = append(out.Reviewers, r.Login)
	}
	for _, t := range slices.Concat(p.RequestedTeams, p.RequestedReviewersTeams) {
		out.Reviewers = append(out.Reviewers, "team:"+t.Name)
	}
	return out
}

// linked fetches every page of a list that has "next" links.
func linked[T any](ctx context.Context, c *client, next string) ([]T, error) {
	var all []T
	for next != "" {
		var page []T
		h, err := c.get(ctx, next, &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		next = ""
		if m := linkNext.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return all, nil
}

func (g *GitHub) ListPulls(ctx context.Context, fullName string) ([]Pull, error) {
	ps, err := linked[pullJSON](ctx, g.c, "/repos/"+fullName+"/pulls?state=open&per_page=100")
	if err != nil {
		return nil, err
	}
	var out []Pull
	for _, p := range ps {
		out = append(out, p.pull(fullName))
	}
	return out, nil
}

func (g *GitHub) FillReview(ctx context.Context, fullName string, p *Pull) error {
	rs, err := linked[struct {
		User  login  `json:"user"`
		State string `json:"state"`
	}](ctx, g.c, fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", fullName, p.Number))
	if err != nil {
		return err
	}
	var all []review
	for _, r := range rs {
		st := map[string]string{"APPROVED": ReviewApproved, "CHANGES_REQUESTED": ReviewChanges, "DISMISSED": "dismissed"}[r.State]
		all = append(all, review{r.User.Login, st})
	}
	p.Review = decide(all, p.Reviewers)
	return nil
}

func (g *Gitea) ListPulls(ctx context.Context, fullName string) ([]Pull, error) {
	ps, err := pages[pullJSON](ctx, g.c, "/repos/"+fullName+"/pulls") // open ones unless asked
	if err != nil {
		return nil, err
	}
	var out []Pull
	for _, p := range ps {
		out = append(out, p.pull(fullName))
	}
	return out, nil
}

func (g *Gitea) FillReview(ctx context.Context, fullName string, p *Pull) error {
	rs, err := pages[struct {
		User      login  `json:"user"`
		State     string `json:"state"`
		Dismissed bool   `json:"dismissed"`
	}](ctx, g.c, fmt.Sprintf("/repos/%s/pulls/%d/reviews", fullName, p.Number))
	if err != nil {
		return err
	}
	var all []review
	for _, r := range rs {
		st := map[string]string{"APPROVED": ReviewApproved, "REQUEST_CHANGES": ReviewChanges}[r.State]
		if r.Dismissed && st != "" {
			st = "dismissed"
		}
		all = append(all, review{r.User.Login, st})
	}
	p.Review = decide(all, p.Reviewers)
	return nil
}

func (g *GitLab) ListPulls(ctx context.Context, fullName string) ([]Pull, error) {
	type user struct {
		Username string `json:"username"`
	}
	ms, err := linked[struct {
		IID       int    `json:"iid"`
		Title     string `json:"title"`
		WebURL    string `json:"web_url"`
		Draft     bool   `json:"draft"`
		Author    user   `json:"author"`
		Reviewers []user `json:"reviewers"`
		Source    string `json:"source_branch"`
		Target    string `json:"target_branch"`
		SourceID  int    `json:"source_project_id"`
		TargetID  int    `json:"target_project_id"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}](ctx, g.c, projectPath(fullName)+"/merge_requests?state=opened&per_page=100")
	if Forbidden(err) {
		return nil, nil // merge requests are turned off for the project
	}
	if err != nil {
		return nil, err
	}
	var out []Pull
	for _, m := range ms {
		p := Pull{Number: m.IID, Title: m.Title, URL: m.WebURL, Author: m.Author.Username, Head: m.Source, Base: m.Target,
			Fork: m.SourceID != m.TargetID, Draft: m.Draft, CreatedAt: parseTime(m.CreatedAt), UpdatedAt: parseTime(m.UpdatedAt)}
		for _, r := range m.Reviewers {
			p.Reviewers = append(p.Reviewers, r.Username)
		}
		out = append(out, p)
	}
	return out, nil
}

// FillReview knows approvals only.
func (g *GitLab) FillReview(ctx context.Context, fullName string, p *Pull) error {
	var r struct {
		ApprovedBy []struct {
			User struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"approved_by"`
	}
	if _, err := g.c.get(ctx, fmt.Sprintf("%s/merge_requests/%d/approvals", projectPath(fullName), p.Number), &r); err != nil {
		return err
	}
	for _, a := range r.ApprovedBy {
		p.Review = ReviewApproved
		// GitLab keeps listing reviewers after they approved.
		p.Reviewers = slices.DeleteFunc(p.Reviewers, func(n string) bool { return strings.EqualFold(n, a.User.Username) })
	}
	return nil
}

// A plain git server has no pull requests.
func (g *GitHTTP) ListPulls(context.Context, string) ([]Pull, error) { return nil, nil }

func (g *GitHTTP) FillReview(context.Context, string, *Pull) error { return nil }
