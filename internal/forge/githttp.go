package forge

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

// GitHTTP is "any git server": one repository URL, read with git's smart
// HTTP protocol (the ref advertisement, like `git ls-remote`), so the server
// needs no git binary and no API. It knows branches, not commit graphs, so
// Compare is unavailable; devices still report exact per-remote state.
type GitHTTP struct {
	c    *client
	repo string // https://host/path/repo(.git)
	user string
}

func newGitHTTP(c *client, repoURL, token string) (*GitHTTP, error) {
	u, err := url.Parse(repoURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return nil, errors.New("enter the repository's HTTPS URL, e.g. https://git.example.com/me/project.git")
	}
	g := &GitHTTP{c: c, repo: strings.TrimSuffix(repoURL, "/")}
	// Token as "user:token" or just a token (sent as the password).
	if user, pass, ok := strings.Cut(token, ":"); ok {
		g.user, c.token = user, pass
	}
	return g, nil
}

func (g *GitHTTP) Kind() string { return "git" }

func (g *GitHTTP) fullName() string {
	u, _ := url.Parse(g.repo)
	return strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
}

func (g *GitHTTP) Whoami(ctx context.Context) (string, error) {
	if _, err := g.refs(ctx); err != nil {
		return "", err
	}
	if g.user != "" {
		return g.user, nil
	}
	if g.c.token != "" {
		return "token", nil
	}
	return "anonymous", nil
}

func (g *GitHTTP) ListRepos(ctx context.Context) ([]Repo, error) {
	refs, err := g.refs(ctx)
	if err != nil {
		return nil, err
	}
	r := Repo{FullName: g.fullName(), HTMLURL: strings.TrimSuffix(g.repo, ".git"), CloneURL: g.repo}
	if h, ok := refs["HEAD"]; ok {
		for name, oid := range refs {
			if strings.HasPrefix(name, "refs/heads/") && oid == h {
				r.DefaultBranch = strings.TrimPrefix(name, "refs/heads/")
				if r.DefaultBranch == "main" || r.DefaultBranch == "master" {
					break
				}
			}
		}
	}
	return []Repo{r}, nil
}

func (g *GitHTTP) ListBranches(ctx context.Context, _ string) ([]Branch, error) {
	refs, err := g.refs(ctx)
	if err != nil {
		return nil, err
	}
	var out []Branch
	for name, oid := range refs {
		if b, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			out = append(out, Branch{Name: b, OID: oid})
		}
	}
	return out, nil
}

func (g *GitHTTP) Compare(context.Context, string, string, string) (Comparison, error) {
	return Comparison{}, ErrNotFound
}

// refs fetches the upload-pack ref advertisement (protocol v0/v1).
func (g *GitHTTP) refs(ctx context.Context) (map[string]string, error) {
	base := g.repo
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/info/refs?service=git-upload-pack", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "git/2.0 repo-tracker/"+version.Version)
	if g.c.token != "" {
		user := g.user
		if user == "" {
			user = "git"
		}
		req.SetBasicAuth(user, g.c.token)
	}
	resp, err := g.c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, &APIError{Status: resp.StatusCode, Body: "authentication failed (token or user:token)"}
	case resp.StatusCode != http.StatusOK:
		return nil, &APIError{Status: resp.StatusCode, Body: resp.Status}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-git-upload-pack-advertisement" {
		return nil, fmt.Errorf("%s doesn't speak git's smart HTTP protocol (got %q)", base, ct)
	}
	return parseAdvertisement(io.LimitReader(resp.Body, 16<<20))
}

// parseAdvertisement reads pkt-lines: "# service=git-upload-pack", flush,
// then "<oid> <ref>[\0caps]" lines until flush.
func parseAdvertisement(r io.Reader) (map[string]string, error) {
	br := bufio.NewReader(r)
	refs := map[string]string{}
	flushes := 0
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) && flushes > 0 {
				return refs, nil
			}
			return nil, fmt.Errorf("bad ref advertisement: %w", err)
		}
		n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
		if err != nil {
			return nil, fmt.Errorf("bad pkt-line length %q", hdr)
		}
		if n == 0 {
			flushes++
			if flushes == 2 {
				return refs, nil
			}
			continue
		}
		if n < 4 {
			return nil, fmt.Errorf("bad pkt-line length %d", n)
		}
		buf := make([]byte, n-4)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		line := strings.TrimSuffix(string(buf), "\n")
		if strings.HasPrefix(line, "# service=") {
			continue
		}
		line, _, _ = strings.Cut(line, "\x00")
		oid, name, ok := strings.Cut(line, " ")
		if !ok || name == "capabilities^{}" {
			continue
		}
		if strings.HasSuffix(name, "^{}") {
			continue // peeled tags
		}
		refs[name] = oid
	}
}
