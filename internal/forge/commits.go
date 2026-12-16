package forge

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// Commit is one commit of a branch's history, as a forge lists it.
type Commit struct {
	OID     string
	Parents []string
	At      int64 // committer time
	Subject string
}

// CommitLister is a forge that can list a branch's history, newest first,
// a page at a time (pages count from 1). Plain git servers can't.
type CommitLister interface {
	Commits(ctx context.Context, fullName, ref string, page, perPage int) ([]Commit, error)
}

// Subject is the first line of a commit message.
func Subject(msg string) string {
	s, _, _ := strings.Cut(msg, "\n")
	return strings.TrimSpace(s)
}

// ghCommit is a commit as GitHub and Gitea list it.
type ghCommit struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

func (c ghCommit) commit() Commit {
	out := Commit{OID: c.SHA, At: parseTime(c.Commit.Committer.Date), Subject: Subject(c.Commit.Message)}
	for _, p := range c.Parents {
		out.Parents = append(out.Parents, p.SHA)
	}
	return out
}

func (g *GitHub) Commits(ctx context.Context, fullName, ref string, page, perPage int) ([]Commit, error) {
	var cs []ghCommit
	q := url.Values{"sha": {ref}, "per_page": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)}}
	if _, err := g.c.get(ctx, "/repos/"+fullName+"/commits?"+q.Encode(), &cs); err != nil {
		return nil, err
	}
	out := make([]Commit, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.commit())
	}
	return out, nil
}

func (g *Gitea) Commits(ctx context.Context, fullName, ref string, page, perPage int) ([]Commit, error) {
	var cs []ghCommit
	q := url.Values{"sha": {ref}, "limit": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)},
		"stat": {"false"}, "verification": {"false"}, "files": {"false"}}
	if _, err := g.c.get(ctx, "/repos/"+fullName+"/commits?"+q.Encode(), &cs); err != nil {
		return nil, err
	}
	out := make([]Commit, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.commit())
	}
	return out, nil
}

func (g *GitLab) Commits(ctx context.Context, fullName, ref string, page, perPage int) ([]Commit, error) {
	var cs []struct {
		ID            string   `json:"id"`
		ParentIDs     []string `json:"parent_ids"`
		Title         string   `json:"title"`
		CommittedDate string   `json:"committed_date"`
	}
	q := url.Values{"ref_name": {ref}, "per_page": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)}}
	if _, err := g.c.get(ctx, projectPath(fullName)+"/repository/commits?"+q.Encode(), &cs); err != nil {
		return nil, err
	}
	out := make([]Commit, 0, len(cs))
	for _, c := range cs {
		out = append(out, Commit{OID: c.ID, Parents: c.ParentIDs, At: parseTime(c.CommittedDate), Subject: Subject(c.Title)})
	}
	return out, nil
}
