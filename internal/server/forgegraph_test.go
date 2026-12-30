package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// A repo only on a Gitea forge, 250 commits long: its graph pages through
// the forge's history as it grows, from cache once read.
func TestForgeHistoryGraph(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	oid := func(i int) string { return fmt.Sprintf("%040d", i) }
	var calls atomic.Int32
	maxPage := 100
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/repos/me/solo/commits", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		limit = min(limit, maxPage)
		from, _ := strconv.Atoi(strings.TrimLeft(q.Get("sha"), "0"))
		var out []map[string]any
		for i := from - (page-1)*limit; i > from-page*limit && i >= 0; i-- {
			c := map[string]any{"sha": oid(i), "parents": []map[string]string{},
				"commit": map[string]any{"message": fmt.Sprintf("commit %d\n\nbody", i),
					"committer": map[string]string{"date": time.Unix(int64(1_700_000_000+i*60), 0).UTC().Format(time.RFC3339)}}}
			if i > 0 {
				c["parents"] = []map[string]string{{"sha": oid(i - 1)}}
			}
			out = append(out, c)
		}
		json.NewEncoder(w).Encode(out)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	acc := h.addForge(t, "gitea", ts.URL, "tok")
	tx, _ := h.srv.DB.BeginTx(ctx, nil)
	rid, err := createRepo(ctx, tx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	res, _ := h.srv.DB.Exec(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch)
		VALUES (?, ?, 'me/solo', 'test/me/solo', '', 'main')`, acc, rid)
	fr, _ := res.LastInsertId()
	h.srv.DB.Exec(`INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, 'main', ?)`, fr, oid(249))

	g, err := h.srv.repoGraph(ctx, rid, nil, 60, true, false)
	if err != nil || g == nil {
		t.Fatalf("graph %v %v", g, err)
	}
	if len(g.Rows) != 60 || !g.More || g.Rows[0].Subject != "commit 249" || calls.Load() != 2 {
		t.Fatalf("first view: %d rows, more %v, %q, %d calls", len(g.Rows), g.More, g.Rows[0].Subject, calls.Load())
	}
	if l := g.Rows[0].Labels; len(l) != 1 || l[0].Text != "test:main" || l[0].Class != "forge" {
		t.Fatalf("forge tip label %+v", l)
	}
	if g.Unpushed {
		t.Fatal("forge commits are pushed")
	}
	// Cached: the same view reads nothing.
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 60, true, false); calls.Load() != 2 || len(g.Rows) != 60 {
		t.Fatalf("cached view made %d calls", calls.Load())
	}
	// Scrolled back: the last page (50 commits) ends the history.
	g, _ = h.srv.repoGraph(ctx, rid, nil, 300, true, false)
	if len(g.Rows) != 250 || g.More || g.Truncated || calls.Load() != 3 {
		t.Fatalf("whole history: %d rows, more %v, truncated %v, %d calls", len(g.Rows), g.More, g.Truncated, calls.Load())
	}

	// The tip moves to a commit already read: nothing to fetch.
	move := func(i int) {
		h.srv.DB.Exec(`UPDATE forge_branches SET oid = ? WHERE forge_repo_id = ?`, oid(i), fr)
	}
	move(245)
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 300, true, false); len(g.Rows) != 246 || g.Rows[0].Subject != "commit 245" || calls.Load() != 3 {
		t.Fatalf("moved back: %d rows, %d calls", len(g.Rows), calls.Load())
	}
	// A push: a read-only view (no fetching) keeps the history as last read;
	// a signed-in one reads only down to it, and the old end is still there.
	move(260)
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 300, false, false); g == nil || len(g.Rows) != 246 || calls.Load() != 3 {
		t.Fatalf("read-only view after a push: %v, %d calls", g, calls.Load())
	}
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 300, true, false); len(g.Rows) != 261 || g.Rows[0].Subject != "commit 260" || g.Truncated || calls.Load() != 4 {
		t.Fatalf("after a push: %d rows, truncated %v, %d calls", len(g.Rows), g.Truncated, calls.Load())
	}

	// A forge that caps pages below what's asked for (Gitea's default) isn't
	// at the end of its history, even where an older version noted it was.
	maxPage = 50
	h.srv.DB.Exec(`DELETE FROM forge_commits WHERE forge_repo_id = ? AND oid < ?`, fr, oid(211))
	h.srv.DB.Exec(`UPDATE forge_history SET done = 1`)
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 60, true, false); len(g.Rows) != 60 || !g.More || g.Rows[59].Subject != "commit 201" {
		t.Fatalf("capped pages: %d rows, more %v", len(g.Rows), g.More)
	}
	for range 2 {
		g, _ = h.srv.repoGraph(ctx, rid, nil, 300, true, false)
	}
	if len(g.Rows) != 261 || g.More || g.Truncated {
		t.Fatalf("capped pages, scrolled back: %d rows, more %v", len(g.Rows), g.More)
	}

	// The page loads more through /repos/{slug}/graph.
	web := h.login()
	part := h.get(web, "/repos/solo/graph?graph_rows=120")
	if !strings.Contains(part, `id="graph-card"`) || !strings.Contains(part, `data-more-url="/repos/solo/graph?graph_rows=180"`) ||
		strings.Contains(part, "<html") {
		t.Fatalf("graph part:\n%s", part)
	}
	// The Squashed button's cookie: one straight branch is one point.
	req, _ := http.NewRequest("GET", h.http.URL+"/repos/solo/graph?graph_rows=120", nil)
	req.AddCookie(&http.Cookie{Name: "graphSquash", Value: "1"})
	resp, err := web.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if sq := string(body); !strings.Contains(sq, "120 commits") || !strings.Contains(sq, "graph_rows=240") || strings.Count(sq, "<circle") != 2 ||
		!strings.Contains(sq, "commit 141") {
		t.Fatalf("squashed part:\n%s", sq)
	}
	if page := h.get(web, "/repos/solo"); !strings.Contains(page, `data-mode="timeline"`) || !strings.Contains(page, `data-rows="60"`) {
		t.Fatal("repo page should start in the timeline with 60 rows")
	}
}

// A graph the server lost (sent to a server too old to keep it) is asked
// for again, of agents that send graphs, at most every graphsWantedEvery.
func TestReconcileAsksForMissingGraphs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	laptop := h.device("laptop", proto.PrivacyPaths)
	fixtures.Clean(t, laptop.root, "one")
	laptop.sync(t) // reconciles before its flush, so the server asks again:
	laptop.sync(t) // settled after this one
	if n := h.count(`SELECT COUNT(*) FROM repo_refs WHERE graph_at > 0 AND graph != '[]'`); n != 1 {
		t.Fatalf("graph not stored: %d", n)
	}
	lose := func() { h.srv.DB.Exec(`UPDATE repo_refs SET graph = '[]', graph_at = 0, graph_asked_at = 0`) }
	got := func() int { return h.count(`SELECT COUNT(*) FROM repo_refs WHERE graph_at > 0 AND graph != '[]'`) }
	resync := func() { laptop.sync(t); laptop.sync(t) } // asked on one, re-collected on the next

	for _, ver := range []string{"", "v0.3.3"} {
		lose()
		h.srv.DB.Exec(`UPDATE devices SET agent_version = ?`, ver)
		if resync(); got() != 0 {
			t.Fatalf("agent %q doesn't send graphs and shouldn't be asked", ver)
		}
	}
	lose()
	h.srv.DB.Exec(`UPDATE devices SET agent_version = 'v0.3.5'`)
	if resync(); got() != 1 {
		t.Fatal("missing graph not asked for again")
	}
	// Asked lately: not again until graphsWantedEvery passes.
	h.srv.DB.Exec(`UPDATE repo_refs SET graph = '[]', graph_at = 0`)
	if resync(); got() != 0 {
		t.Fatal("asked again too soon")
	}
}
