package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
)

func TestGitLab(t *testing.T) {
	var ts *httptest.Server
	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer glpat" {
			w.WriteHeader(401)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			j(w, map[string]string{"username": "me"})
		}
	})
	mux.HandleFunc("/api/v4/projects", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.URL.Query().Get("page") == "2" {
			j(w, []map[string]any{{"path_with_namespace": "grp/sub/b", "web_url": "https://gl.test/grp/sub/b", "visibility": "public",
				"mirror": true, "import_url": "https://github.com/me/b.git"}})
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/v4/projects?page=2>; rel="next"`, ts.URL))
		j(w, []map[string]any{{"path_with_namespace": "me/a", "web_url": "https://gl.test/me/a", "default_branch": "main",
			"visibility": "private", "last_activity_at": "2026-12-01T10:00:00Z", "forked_from_project": map[string]int{"id": 1}}})
	})
	mux.HandleFunc("/api/v4/projects/me%2Fa/repository/branches", func(w http.ResponseWriter, r *http.Request) {
		j(w, []map[string]any{{"name": "main", "commit": map[string]string{"id": "aaa"}}})
	})
	mux.HandleFunc("/api/v4/projects/me%2Fa/repository/compare", func(w http.ResponseWriter, r *http.Request) {
		n := map[string]int{"base>head": 3, "head>base": 1}[r.URL.Query().Get("from")+">"+r.URL.Query().Get("to")]
		j(w, map[string]any{"commits": make([]struct{}, n)})
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	f, err := New("gitlab", ts.URL, "glpat")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if u, err := f.Whoami(ctx); err != nil || u != "me" {
		t.Fatalf("whoami %q %v", u, err)
	}
	repos, err := f.ListRepos(ctx)
	if err != nil || len(repos) != 2 {
		t.Fatalf("repos %v %v", repos, err)
	}
	if !repos[0].Private || !repos[0].Fork || repos[1].OriginalURL != "https://github.com/me/b.git" {
		t.Errorf("repo fields: %+v", repos)
	}
	bs, err := f.ListBranches(ctx, "me/a")
	if err != nil || len(bs) != 1 || bs[0].OID != "aaa" {
		t.Fatalf("branches %v %v", bs, err)
	}
	cmp, err := f.Compare(ctx, "me/a", "base", "head")
	if err != nil || cmp.Ahead != 3 || cmp.Behind != 1 {
		t.Fatalf("compare %+v %v", cmp, err)
	}
}

// A real repository served the way git http-backend serves it.
func TestGitHTTP(t *testing.T) {
	fixtures.Isolate(t)
	repo := fixtures.Clean(t, t.TempDir(), "proj")
	fixtures.Git(t, repo, "branch", "feature")
	fixtures.Git(t, repo, "tag", "-a", "v1", "-m", "v1")
	head := fixtures.Git(t, repo, "rev-parse", "HEAD")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me/proj.git/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
			w.WriteHeader(404)
			return
		}
		if u, p, ok := r.BasicAuth(); !ok || u != "me" || p != "s3cret" {
			w.WriteHeader(401)
			return
		}
		out, err := exec.Command("git", "upload-pack", "--advertise-refs", "--stateless-rpc", repo).Output()
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
		w.Write(out)
	}))
	defer ts.Close()
	ctx := context.Background()

	bad, _ := New("git", ts.URL+"/me/proj.git", "wrong")
	if _, err := bad.Whoami(ctx); err == nil || !strings.Contains(err.Error(), "authentication") {
		t.Fatalf("bad credentials: %v", err)
	}
	f, err := New("git", ts.URL+"/me/proj.git", "me:s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if u, err := f.Whoami(ctx); err != nil || u != "me" {
		t.Fatalf("whoami %q %v", u, err)
	}
	repos, err := f.ListRepos(ctx)
	if err != nil || len(repos) != 1 || repos[0].FullName != "me/proj" || repos[0].DefaultBranch != "main" {
		t.Fatalf("repos %+v %v", repos, err)
	}
	bs, err := f.ListBranches(ctx, "me/proj")
	if err != nil || len(bs) != 2 {
		t.Fatalf("branches %+v %v", bs, err)
	}
	for _, b := range bs {
		if b.OID != head {
			t.Errorf("%s = %s, want %s", b.Name, b.OID, head)
		}
	}
	if _, err := New("git", "ssh://host/x", ""); err == nil {
		t.Error("ssh URL accepted")
	}
}
