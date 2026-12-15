package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// fakeForge serves a minimal GitHub (under /api/v3) and Gitea (under /api/v1).
type fakeForge struct {
	ts       *httptest.Server
	branches map[string]string // name → sha
	known    map[string]bool   // commits the forge has
	ahead    map[string]int    // "base...head" → commits in head not in base
	calls    atomic.Int32
}

func newFakeForge(t *testing.T) *fakeForge {
	f := &fakeForge{branches: map[string]string{}, known: map[string]bool{}, ahead: map[string]int{}}
	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	auth := func(w http.ResponseWriter, r *http.Request, want string) bool {
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(401)
			return false
		}
		f.calls.Add(1)
		return true
	}
	// GitHub
	mux.HandleFunc("/api/v3/user", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r, "Bearer gh-token") {
			j(w, map[string]string{"login": "me"})
		}
	})
	mux.HandleFunc("/api/v3/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		if r.URL.Query().Get("page") == "2" {
			j(w, []map[string]any{{"full_name": "me/forge-only", "html_url": "https://github.example/me/forge-only",
				"default_branch": "main", "pushed_at": "2026-01-01T00:00:00Z", "archived": true}})
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/v3/user/repos?page=2>; rel="next"`, f.ts.URL))
		j(w, []map[string]any{{"full_name": "me/proj", "html_url": "https://github.example/me/proj",
			"ssh_url": "git@github.example:me/proj.git", "default_branch": "main",
			"pushed_at": time.Now().UTC().Format(time.RFC3339), "private": true}})
	})
	mux.HandleFunc("/api/v3/repos/me/proj/branches", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		var out []map[string]any
		for n, sha := range f.branches {
			out = append(out, map[string]any{"name": n, "commit": map[string]string{"sha": sha}})
		}
		j(w, out)
	})
	mux.HandleFunc("/api/v3/repos/me/forge-only/branches", func(w http.ResponseWriter, r *http.Request) { j(w, []any{}) })
	mux.HandleFunc("/api/v3/repos/me/proj/compare/", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "Bearer gh-token") {
			return
		}
		spec := strings.TrimPrefix(r.URL.Path, "/api/v3/repos/me/proj/compare/")
		base, head, _ := strings.Cut(spec, "...")
		if !f.known[base] || !f.known[head] {
			w.WriteHeader(404)
			return
		}
		j(w, map[string]int{"ahead_by": f.ahead[base+"..."+head], "behind_by": f.ahead[head+"..."+base]})
	})
	// Gitea
	mux.HandleFunc("/api/v1/user", func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r, "token gt-token") {
			j(w, map[string]string{"login": "me"})
		}
	})
	mux.HandleFunc("/api/v1/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r, "token gt-token") {
			return
		}
		j(w, []map[string]any{{"full_name": "me/proj", "html_url": "https://git.home.lan/me/proj",
			"default_branch": "main", "updated_at": "2026-12-01T00:00:00Z", "mirror": true,
			"original_url": "https://github.example/me/proj.git"}})
	})
	mux.HandleFunc("/api/v1/user/orgs", func(w http.ResponseWriter, r *http.Request) { j(w, []any{}) })
	mux.HandleFunc("/api/v1/repos/me/proj/branches", func(w http.ResponseWriter, r *http.Request) {
		j(w, []map[string]any{{"name": "main", "commit": map[string]string{"id": "abc"}}})
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func (h *harness) addForge(t *testing.T, kind, base, token string) int64 {
	t.Helper()
	enc, err := h.srv.seal(token)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.srv.DB.Exec(`INSERT INTO forge_accounts (kind, base_url, host, token_enc, created_at) VALUES (?, ?, ?, ?, ?)`,
		kind, base, "test", enc, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestForgeSyncAndCompare(t *testing.T) {
	h := newHarness(t)
	ff := newFakeForge(t)
	d := h.device("laptop", proto.PrivacyMeta)
	ctx := context.Background()

	// Local clone of "me/proj" with 2 unpushed commits; meanwhile the forge
	// got 1 commit the laptop hasn't fetched.
	clone, bare := fixtures.WithUpstream(t, d.root, "proj")
	up := fixtures.Git(t, clone, "rev-parse", "origin/main")
	other := filepath.Join(t.TempDir(), "other")
	fixtures.Git(t, d.root, "clone", "-q", bare, other)
	fixtures.Commit(t, other, "README.md", "forge work")
	fixtures.Git(t, other, "push", "-q")
	forgeHead := fixtures.Git(t, other, "rev-parse", "HEAD")
	fixtures.Commit(t, clone, "README.md", "local 1")
	fixtures.Commit(t, clone, "README.md", "local 2")
	fixtures.Git(t, clone, "remote", "set-url", "origin", "git@github.example:me/proj.git")
	d.sync(t)

	ff.branches["main"] = forgeHead
	ff.known[up], ff.known[forgeHead] = true, true
	ff.ahead[up+"..."+forgeHead] = 1

	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	h.srv.syncAccountLogged(ctx, gh)
	var lastErr string
	h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts WHERE id = ?`, gh).Scan(&lastErr)
	if lastErr != "" {
		t.Fatalf("sync error: %s", lastErr)
	}
	if n := h.count(`SELECT COUNT(*) FROM forge_repos`); n != 2 {
		t.Fatalf("forge repos %d (pagination?)", n)
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos fr WHERE full_name = 'me/proj'
		AND repo_id = (SELECT repo_id FROM checkouts WHERE name = 'proj')`); n != 1 {
		t.Fatal("forge repo not linked to the local checkout's repo")
	}

	cos, err := h.srv.loadCheckouts(ctx, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var fc *ForgeCompare
	for _, c := range cos {
		if c.Name == "proj" {
			fc = c.Forge
		}
	}
	if fc == nil || !fc.Known || fc.InSync || fc.LocalAhead != 2 || fc.LocalBehind != 1 {
		t.Fatalf("compare: %+v", fc)
	}

	// Steady state: a second sync with no new pushes lists repos only.
	before := ff.calls.Load()
	h.srv.DB.Exec(`UPDATE forge_repos SET pushed_at = branches_at`) // nothing pushed since
	h.srv.syncAccountLogged(ctx, gh)
	if got := ff.calls.Load() - before; got > 3 {
		t.Errorf("steady-state sync made %d API calls", got)
	}

	// Gitea mirror of the same project: merges once a checkout has both remotes.
	gt := h.addForge(t, "gitea", ff.ts.URL, "gt-token")
	h.srv.syncAccountLogged(ctx, gt)
	fixtures.Git(t, clone, "remote", "add", "home", "https://git.home.lan/me/proj")
	d.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM forge_repos WHERE full_name = 'me/proj'`); n != 1 {
		t.Fatalf("GitHub and Gitea copies not merged: %d repos", n)
	}

	web := h.login()
	page := h.get(web, "/")
	for _, want := range []string{"forge-only", "me/proj"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	h.get(web, "/forges")

	// Wrong secret key → clear error, no crash.
	h.srv.SecretKey = []byte("other")
	h.srv.syncAccountLogged(ctx, gh)
	h.srv.DB.QueryRow(`SELECT last_error FROM forge_accounts WHERE id = ?`, gh).Scan(&lastErr)
	if !strings.Contains(lastErr, "decrypt") {
		t.Errorf("expected decrypt error, got %q", lastErr)
	}
}
