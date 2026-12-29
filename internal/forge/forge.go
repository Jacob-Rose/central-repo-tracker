// Package forge talks to code hosts (GitHub, Gitea/Forgejo, GitLab, any git
// server over HTTPS) with read-only
// API calls: list repos, branches, pull requests and issues, compare commits.
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

var ErrNotFound = errors.New("not found")

type Repo struct {
	FullName      string // owner/name
	HTMLURL       string
	CloneURL      string
	SSHURL        string
	DefaultBranch string
	Description   string
	Private       bool
	Archived      bool
	Fork          bool
	Mirror        bool
	OriginalURL   string // what a mirror mirrors (Gitea), if known
	// MirrorInterval is how often a pull mirror fetches its original
	// (Gitea), so lagging behind it for that long is expected.
	MirrorInterval time.Duration
	PushedAt       int64
	// OpenPulls is at least the number of open pull requests (GitHub's count
	// has issues in it), so 0 saves asking for them. -1: unknown.
	OpenPulls int
	// OpenIssues is the same for issues (GitHub's has pull requests in it).
	OpenIssues int
}

type Branch struct {
	Name string
	OID  string
}

// Comparison of head against base: Ahead = commits in head not in base,
// Behind = commits in base not in head.
type Comparison struct {
	Ahead, Behind int
}

type Forge interface {
	Kind() string
	Whoami(ctx context.Context) (string, error)
	ListRepos(ctx context.Context) ([]Repo, error)
	ListBranches(ctx context.Context, fullName string) ([]Branch, error)
	// Compare returns ErrNotFound if either commit is unknown to the forge
	// (e.g. it only exists on a laptop).
	Compare(ctx context.Context, fullName, base, head string) (Comparison, error)
	ListPulls(ctx context.Context, fullName string) ([]Pull, error) // the open ones
	// FillReview sets p.Review, and takes who already answered off p.Reviewers.
	FillReview(ctx context.Context, fullName string, p *Pull) error
	ListIssues(ctx context.Context, fullName string) ([]Issue, error) // the open ones, without pull requests
}

// New returns a client. baseURL is the web URL (https://github.com,
// https://git.example.com); the API URL is derived from it.
func New(kind, baseURL, token string) (Forge, error) {
	baseURL = strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	c := &client{token: token, http: &http.Client{Timeout: 30 * time.Second}}
	switch kind {
	case "github":
		if baseURL == "" || baseURL == "https://github.com" {
			c.api = "https://api.github.com"
		} else {
			c.api = baseURL + "/api/v3" // GitHub Enterprise Server
		}
		c.auth = "Bearer " + token
		return &GitHub{c}, nil
	case "gitea", "forgejo":
		if baseURL == "" {
			return nil, errors.New("Gitea needs its base URL")
		}
		c.api = baseURL + "/api/v1"
		c.auth = "token " + token
		return &Gitea{c}, nil
	case "gitlab":
		if baseURL == "" {
			baseURL = "https://gitlab.com"
		}
		c.api = baseURL + "/api/v4"
		c.auth = "Bearer " + token
		return &GitLab{c}, nil
	case "git":
		return newGitHTTP(c, baseURL, token)
	}
	return nil, fmt.Errorf("unknown forge kind %q", kind)
}

type client struct {
	api   string
	auth  string
	token string
	http  *http.Client
}

type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("forge API %d: %s", e.Status, e.Body) }

// get fetches path (relative to the API root, or absolute) into out and
// returns the response headers.
func (c *client) get(ctx context.Context, path string, out any) (http.Header, error) {
	url := path
	if !strings.HasPrefix(path, "http") {
		url = c.api + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "repo-tracker/"+version.Version)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return resp.Header, ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.Header, &APIError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return resp.Header, json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

func parseTime(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.Unix()
}
