package localui

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestLocalUI(t *testing.T) {
	fixtures.Isolate(t)
	st, err := agent.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	// meta privacy for the server, yet the local UI shows file names.
	st.AddRoot(agent.Root{Path: root, Privacy: proto.PrivacyMeta})
	clone, _ := fixtures.WithUpstream(t, root, "proj")
	mirror := filepath.Join(t.TempDir(), "m.git")
	fixtures.Git(t, root, "init", "-q", "--bare", mirror)
	fixtures.Git(t, clone, "remote", "add", "gitea", mirror)
	fixtures.Git(t, clone, "push", "-q", "gitea", "main")
	fixtures.Commit(t, clone, "README.md", "x")
	fixtures.Git(t, clone, "push", "-q", "origin", "main")
	fixtures.Write(t, filepath.Join(clone, "secret-plan.txt"), "hi")

	ui, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	ui.Coll.Resolve = nil
	ts := httptest.NewServer(nil)
	defer ts.Close()
	ts.Config.Handler = ui.Handler(ts.Listener.Addr().String())

	get := func(c *http.Client, url string, host string) (int, string) {
		req, _ := http.NewRequest("GET", url, nil)
		if host != "" {
			req.Host = host
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get(http.DefaultClient, ts.URL+"/", ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := get(http.DefaultClient, ts.URL+"/?t="+ui.Token, "evil.example:80"); code != 403 {
		t.Fatalf("foreign Host header: %d", code)
	}
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	code, page := get(c, ts.URL+"/?t="+ui.Token, "")
	if code != 200 {
		t.Fatalf("with token: %d %s", code, page)
	}
	for _, want := range []string{"proj", "gitea", "unpushed: main ↑1", "↑1 gitea", "secret-plan.txt", "1 untracked"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if code, page := get(c, ts.URL+"/?show=attention", ""); code != 200 || !strings.Contains(page, "proj") {
		t.Errorf("attention filter: %d", code)
	}
	resp, _ := c.PostForm(ts.URL+"/open", map[string][]string{"key": {"nope"}})
	if resp.StatusCode != 404 {
		t.Errorf("open unknown key: %d", resp.StatusCode)
	}
	resp.Body.Close()
}
