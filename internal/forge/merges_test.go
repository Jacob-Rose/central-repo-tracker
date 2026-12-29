package forge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestListMerges(t *testing.T) {
	const at = `"merged_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-02T00:00:00Z"`
	const ghLike = `[{"number": 7, "head": {"ref": "fix", "sha": "aaa"}, "merge_commit_sha": "bbb", ` + at + `},
		{"number": 8, "head": {"ref": "no", "sha": "ccc"}, "merge_commit_sha": "ddd", "merged_at": null, "updated_at": "2026-12-02T00:00:00Z"}]`
	answers := map[string]string{
		"/api/v3/repos/me/a/pulls?state=closed&sort=updated&direction=desc&per_page=100&page=1": ghLike,
		"/api/v1/repos/me/a/pulls?state=closed&sort=recentupdate&limit=50&page=1":               ghLike,
		"/api/v4/projects/me%2Fa/merge_requests?state=merged&order_by=updated_at&sort=desc&per_page=100&page=1": `[
			{"iid": 7, "source_branch": "fix", "sha": "aaa", "squash_commit_sha": "bbb", "merge_commit_sha": "eee", ` + at + `},
			{"iid": 8, "source_branch": "ff", "sha": "ccc", "squash_commit_sha": null, "merge_commit_sha": null, ` + at + `}]`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.RequestURI()]
		if !ok {
			t.Errorf("unexpected call %s", r.URL.RequestURI())
		}
		w.Write([]byte(a))
	}))
	defer ts.Close()
	want := []Merge{{Number: 7, Head: "fix", HeadOID: "aaa", Landed: "bbb",
		MergedAt: parseTime("2026-12-01T00:00:00Z"), UpdatedAt: parseTime("2026-12-02T00:00:00Z")}}
	for _, kind := range []string{"github", "gitea", "gitlab"} {
		f, err := New(kind, ts.URL, "tok")
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.(MergeLister).ListMerges(context.Background(), "me/a", 0)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v %v", kind, got, err)
		}
	}
}

func TestMergesBackStops(t *testing.T) {
	read := 0
	page := func(int) ([]Merge, error) {
		read++
		return []Merge{{HeadOID: "a", Landed: "b", UpdatedAt: int64(100 - read*10)}}, nil
	}
	if ms, _ := mergesBack(75, 1, page); len(ms) != 3 || read != 3 {
		t.Fatalf("%d merges, %d pages", len(ms), read)
	}
	read = 0
	mergesBack(0, 1, page)
	if read != mergePages {
		t.Fatalf("%d pages", read)
	}
}
