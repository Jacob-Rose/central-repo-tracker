package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCommits(t *testing.T) {
	gh := []map[string]any{{"sha": "c2", "parents": []map[string]string{{"sha": "c1"}, {"sha": "x9"}},
		"commit": map[string]any{"message": "Merge it\n\nbody", "committer": map[string]string{"date": "2026-12-01T10:00:00Z"}}}}
	mux := http.NewServeMux()
	var got map[string]string
	record := func(r *http.Request) {
		got = map[string]string{}
		for k := range r.URL.Query() {
			got[k] = r.URL.Query().Get(k)
		}
	}
	mux.HandleFunc("/api/v3/repos/me/a/commits", func(w http.ResponseWriter, r *http.Request) { record(r); json.NewEncoder(w).Encode(gh) })
	mux.HandleFunc("/api/v1/repos/me/a/commits", func(w http.ResponseWriter, r *http.Request) { record(r); json.NewEncoder(w).Encode(gh) })
	mux.HandleFunc("/api/v4/projects/me%2Fa/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		json.NewEncoder(w).Encode([]map[string]any{{"id": "c2", "parent_ids": []string{"c1"}, "title": "Fix", "committed_date": "2026-12-01T10:00:00Z"}})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, c := range []struct{ kind, pageParam string }{{"github", "page"}, {"gitea", "page"}, {"gitlab", "page"}} {
		f, err := New(c.kind, ts.URL, "tok")
		if err != nil {
			t.Fatal(err)
		}
		cs, err := f.(CommitLister).Commits(context.Background(), "me/a", "feature/x", 2, 50)
		if err != nil || len(cs) != 1 || cs[0].OID != "c2" || cs[0].Parents[0] != "c1" || cs[0].At != 1796119200 {
			t.Fatalf("%s: %+v %v", c.kind, cs, err)
		}
		if c.kind != "gitlab" && (cs[0].Subject != "Merge it" || len(cs[0].Parents) != 2) {
			t.Errorf("%s subject/parents: %+v", c.kind, cs[0])
		}
		if got["page"] != "2" || (got["sha"] != "feature/x" && got["ref_name"] != "feature/x") {
			t.Errorf("%s query %v", c.kind, got)
		}
	}
	if _, ok := any(&GitHTTP{}).(CommitLister); ok {
		t.Error("plain git can't list commits")
	}
}
