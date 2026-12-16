package server

import (
	"context"
	"encoding/json"
	"fmt"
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
	h := newHarness(t)
	ctx := context.Background()
	oid := func(i int) string { return fmt.Sprintf("%040d", i) }
	var calls atomic.Int32
	tip := 249
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/repos/me/solo/commits", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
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
	h.srv.DB.Exec(`INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, 'main', ?)`, fr, oid(tip))

	g, err := h.srv.repoGraph(ctx, rid, nil, 60, true)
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
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 60, true); calls.Load() != 2 || len(g.Rows) != 60 {
		t.Fatalf("cached view made %d calls", calls.Load())
	}
	// Scrolled back: the last page (50 commits) ends the history.
	g, _ = h.srv.repoGraph(ctx, rid, nil, 300, true)
	if len(g.Rows) != 250 || g.More || g.Truncated || calls.Load() != 3 {
		t.Fatalf("whole history: %d rows, more %v, truncated %v, %d calls", len(g.Rows), g.More, g.Truncated, calls.Load())
	}

	// A push moves the tip: a read-only view (no fetching) has nothing for
	// it yet; a signed-in one starts over from the new tip.
	tip = 245
	h.srv.DB.Exec(`UPDATE forge_branches SET oid = ? WHERE forge_repo_id = ?`, oid(tip), fr)
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 60, false); g != nil || calls.Load() != 3 {
		t.Fatalf("read-only view fetched or kept a stale history: %v, %d calls", g, calls.Load())
	}
	if g, _ = h.srv.repoGraph(ctx, rid, nil, 60, true); g == nil || g.Rows[0].Subject != "commit 245" {
		t.Fatalf("new tip: %+v", g)
	}

	// The page loads more through /repos/{slug}/graph.
	web := h.login()
	part := h.get(web, "/repos/solo/graph?graph_rows=120")
	if !strings.Contains(part, `id="graph-card"`) || !strings.Contains(part, `data-more-url="/repos/solo/graph?graph_rows=180"`) ||
		strings.Contains(part, "<html") {
		t.Fatalf("graph part:\n%s", part)
	}
	if page := h.get(web, "/repos/solo"); !strings.Contains(page, `data-mode="timeline"`) || !strings.Contains(page, `data-rows="60"`) {
		t.Fatal("repo page should start in the timeline with 60 rows")
	}
}

// A graph the server lost (sent to a server too old to keep it) is asked
// for again, of agents that send graphs, at most every graphsWantedEvery.
func TestReconcileAsksForMissingGraphs(t *testing.T) {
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
