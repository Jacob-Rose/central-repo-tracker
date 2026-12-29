package forge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestIssues(t *testing.T) {
	const at = `"created_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-02T00:00:00Z"`
	const ghLike = `[{"number": 3, "title": "Broken", "html_url": "https://f.test/me/a/issues/3", "user": {"login": "bot"}, "comments": 4,
		"assignees": [{"login": "me"}], "labels": [{"name": "bug"}], "milestone": {"title": "v1"}, "pull_request": null, ` + at + `},
		{"number": 4, "title": "A pull request", "user": {"login": "x"}, "pull_request": {"url": "x"}, ` + at + `},
		{"number": 5, "title": "Bare", "user": {"login": "x"}, "assignees": null, "labels": [], "milestone": null, ` + at + `}]`
	answers := map[string]string{
		"/api/v3/repos/me/a/issues?state=open&per_page=100":                ghLike,
		"/api/v1/repos/me/a/issues?state=open&type=issues&limit=50&page=1": ghLike,
		"/api/v4/projects/me%2Fa/issues?state=opened&per_page=100": `[{"iid": 3, "title": "Broken", "web_url": "https://f.test/me/a/issues/3",
			"author": {"username": "bot"}, "user_notes_count": 4, "assignees": [{"username": "me"}], "labels": ["bug"], "milestone": {"title": "v1"}, ` + at + `},
			{"iid": 5, "title": "Bare", "author": {"username": "x"}, "assignees": [], "labels": [], "milestone": null, ` + at + `}]`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.RequestURI()]
		if !ok {
			t.Errorf("unexpected call %s", r.URL.RequestURI())
			w.WriteHeader(404)
			return
		}
		w.Write([]byte(a))
	}))
	defer ts.Close()
	for _, kind := range []string{"github", "gitea", "gitlab"} {
		f, err := New(kind, ts.URL, "tok")
		if err != nil {
			t.Fatal(err)
		}
		is, err := f.ListIssues(context.Background(), "me/a")
		if err != nil || len(is) != 2 {
			t.Fatalf("%s: %+v %v", kind, is, err)
		}
		want := Issue{Number: 3, Title: "Broken", URL: "https://f.test/me/a/issues/3", Author: "bot", Assignees: []string{"me"},
			Labels: []string{"bug"}, Milestone: "v1", Comments: 4, CreatedAt: parseTime("2026-12-01T00:00:00Z"), UpdatedAt: parseTime("2026-12-02T00:00:00Z")}
		if !reflect.DeepEqual(is[0], want) {
			t.Errorf("%s:\n got %+v\nwant %+v", kind, is[0], want)
		}
		if is[1].Number != 5 {
			t.Errorf("%s: %+v", kind, is[1])
		}
	}
}

// Every page is read, however the forge does pages.
func TestIssuePages(t *testing.T) {
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := giteaPage
		if r.URL.Query().Get("page") == "2" {
			n = 1
		} else {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=2>; rel="next"`, ts.URL, r.URL.EscapedPath()))
		}
		fmt.Fprint(w, "["+strings.Repeat(`{"number": 1},`, n-1)+`{"number": 1}]`)
	}))
	defer ts.Close()
	for _, kind := range []string{"github", "gitea", "gitlab"} {
		f, _ := New(kind, ts.URL, "tok")
		if is, err := f.ListIssues(context.Background(), "me/a"); err != nil || len(is) != giteaPage+1 {
			t.Errorf("%s: %d issues, %v", kind, len(is), err)
		}
	}
}

// Issues turned off is no issues, not an error.
func TestIssuesOff(t *testing.T) {
	for kind, status := range map[string]int{"github": http.StatusGone, "gitlab": http.StatusForbidden} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		f, _ := New(kind, ts.URL, "tok")
		if is, err := f.ListIssues(context.Background(), "me/a"); err != nil || is != nil {
			t.Errorf("%s: %v %v", kind, is, err)
		}
		ts.Close()
	}
}
