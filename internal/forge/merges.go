package forge

import (
	"cmp"
	"context"
	"fmt"
)

// Merge is a merged pull request: which commit of the base branch it landed
// as. Squash and rebase merges leave no trace of it in git itself.
type Merge struct {
	Number    int
	Head      string // branch
	HeadOID   string // the branch's tip when it was merged
	Landed    string // the commit that brought it to the base branch
	MergedAt  int64
	UpdatedAt int64
}

// MergeLister is a forge that knows its merged pull requests. Plain git
// servers don't.
type MergeLister interface {
	// ListMerges returns those updated since a time, up to mergePages pages.
	ListMerges(ctx context.Context, fullName string, since int64) ([]Merge, error)
}

// mergePages bounds one read; what's older isn't drawn as merged.
const mergePages = 5

// mergesBack reads pages, most recently updated first, back to since. read
// returns a page as listed; ones without a landing commit are left out.
func mergesBack(since int64, perPage int, read func(page int) ([]Merge, error)) ([]Merge, error) {
	var out []Merge
	for page := 1; page <= mergePages; page++ {
		ms, err := read(page)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.HeadOID != "" && m.Landed != "" {
				out = append(out, m)
			}
		}
		if len(ms) < perPage || ms[len(ms)-1].UpdatedAt < since {
			break
		}
	}
	return out, nil
}

// closedJSON is what GitHub and Gitea have in common.
type closedJSON struct {
	Number int `json:"number"`
	Head   struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	MergedAt  string `json:"merged_at"`        // null: closed without merging
	Landed    string `json:"merge_commit_sha"` // GitHub sets one on unmerged ones too
	UpdatedAt string `json:"updated_at"`
}

func closedMerges(ctx context.Context, c *client, since int64, perPage int, path string) ([]Merge, error) {
	return mergesBack(since, perPage, func(page int) ([]Merge, error) {
		var ps []closedJSON
		if _, err := c.get(ctx, fmt.Sprintf("%s&page=%d", path, page), &ps); err != nil {
			return nil, err
		}
		out := make([]Merge, len(ps))
		for i, p := range ps {
			out[i] = Merge{Number: p.Number, Head: p.Head.Ref, HeadOID: p.Head.SHA, UpdatedAt: parseTime(p.UpdatedAt)}
			if p.MergedAt != "" {
				out[i].Landed, out[i].MergedAt = p.Landed, parseTime(p.MergedAt)
			}
		}
		return out, nil
	})
}

func (g *GitHub) ListMerges(ctx context.Context, fullName string, since int64) ([]Merge, error) {
	return closedMerges(ctx, g.c, since, 100, "/repos/"+fullName+"/pulls?state=closed&sort=updated&direction=desc&per_page=100")
}

func (g *Gitea) ListMerges(ctx context.Context, fullName string, since int64) ([]Merge, error) {
	return closedMerges(ctx, g.c, since, giteaPage, fmt.Sprintf("/repos/%s/pulls?state=closed&sort=recentupdate&limit=%d", fullName, giteaPage))
}

func (g *GitLab) ListMerges(ctx context.Context, fullName string, since int64) ([]Merge, error) {
	return mergesBack(since, 100, func(page int) ([]Merge, error) {
		var ms []struct {
			IID       int    `json:"iid"`
			Source    string `json:"source_branch"`
			SHA       string `json:"sha"`
			Squash    string `json:"squash_commit_sha"`
			Merge     string `json:"merge_commit_sha"`
			MergedAt  string `json:"merged_at"`
			UpdatedAt string `json:"updated_at"`
		}
		_, err := g.c.get(ctx, fmt.Sprintf("%s/merge_requests?state=merged&order_by=updated_at&sort=desc&per_page=100&page=%d", projectPath(fullName), page), &ms)
		if Forbidden(err) {
			return nil, nil // merge requests are turned off for the project
		}
		if err != nil {
			return nil, err
		}
		out := make([]Merge, len(ms))
		for i, m := range ms {
			// A squash can come with a merge commit on top; the squashed
			// commit is the one cut off from the branch.
			out[i] = Merge{Number: m.IID, Head: m.Source, HeadOID: m.SHA, Landed: cmp.Or(m.Squash, m.Merge),
				MergedAt: parseTime(m.MergedAt), UpdatedAt: parseTime(m.UpdatedAt)}
		}
		return out, nil
	})
}
