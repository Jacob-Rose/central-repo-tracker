package forge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestDecide(t *testing.T) {
	for name, c := range map[string]struct {
		rs      []review
		waiting []string
		want    string
	}{
		"none":               {nil, nil, ReviewNone},
		"comment only":       {[]review{{"a", ""}}, nil, ReviewNone},
		"approved":           {[]review{{"a", ReviewApproved}, {"a", ""}}, nil, ReviewApproved},
		"one objects":        {[]review{{"a", ReviewChanges}, {"b", ReviewApproved}}, nil, ReviewChanges},
		"changed their mind": {[]review{{"a", ReviewChanges}, {"A", ReviewApproved}}, nil, ReviewApproved},
		"dismissed":          {[]review{{"a", ReviewChanges}, {"a", "dismissed"}}, nil, ReviewNone},
		"asked again":        {[]review{{"a", ReviewChanges}, {"b", ReviewApproved}}, []string{"A"}, ReviewApproved},
	} {
		if got := decide(c.rs, c.waiting); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestPulls(t *testing.T) {
	const at = `"created_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-02T00:00:00Z"`
	const ghLike = `[{"number": 7, "title": "Fix", "html_url": "https://f.test/me/a/pull/7", "user": {"login": "bot"},
		"requested_reviewers": [{"login": "me"}], "head": {"ref": "fix", "repo": {"full_name": "Me/a"}}, "base": {"ref": "main"}, ` + at + `},
		{"number": 8, "draft": true, "user": {"login": "x"}, "head": {"ref": "main", "repo": null}, "base": {"ref": "main"}, ` + at + `}]`
	answers := map[string]string{
		"/api/v3/repos/me/a/pulls?state=open&per_page=100":   ghLike,
		"/api/v3/repos/me/a/pulls/7/reviews?per_page=100":    `[{"user": {"login": "b"}, "state": "CHANGES_REQUESTED"}]`,
		"/api/v1/repos/me/a/pulls?limit=50&page=1":           ghLike,
		"/api/v1/repos/me/a/pulls/7/reviews?limit=50&page=1": `[{"user": {"login": "b"}, "state": "REQUEST_CHANGES"}]`,
		"/api/v4/projects/me%2Fa/merge_requests?state=opened&per_page=100": `[{"iid": 7, "title": "Fix", "web_url": "https://f.test/me/a/pull/7",
			"author": {"username": "bot"}, "reviewers": [{"username": "me"}, {"username": "b"}], "source_branch": "fix", "target_branch": "main",
			"source_project_id": 1, "target_project_id": 1, ` + at + `},
			{"iid": 8, "draft": true, "author": {"username": "x"}, "source_branch": "main", "target_branch": "main", "source_project_id": 2, "target_project_id": 1, ` + at + `}]`,
		"/api/v4/projects/me%2Fa/merge_requests/7/approvals": `{"approved_by": [{"user": {"username": "b"}}]}`,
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
	ctx := context.Background()
	for kind, review := range map[string]string{"github": ReviewChanges, "gitea": ReviewChanges, "gitlab": ReviewApproved} {
		f, err := New(kind, ts.URL, "tok")
		if err != nil {
			t.Fatal(err)
		}
		ps, err := f.ListPulls(ctx, "me/a")
		if err != nil || len(ps) != 2 {
			t.Fatalf("%s: %+v %v", kind, ps, err)
		}
		if err := f.FillReview(ctx, "me/a", &ps[0]); err != nil {
			t.Fatal(err)
		}
		want := Pull{Number: 7, Title: "Fix", URL: "https://f.test/me/a/pull/7", Author: "bot", Head: "fix", Base: "main",
			Reviewers: []string{"me"}, Review: review, CreatedAt: parseTime("2026-12-01T00:00:00Z"), UpdatedAt: parseTime("2026-12-02T00:00:00Z")}
		if !reflect.DeepEqual(ps[0], want) {
			t.Errorf("%s:\n got %+v\nwant %+v", kind, ps[0], want)
		}
		if !ps[1].Fork || !ps[1].Draft {
			t.Errorf("%s: fork and draft: %+v", kind, ps[1])
		}
	}
}
