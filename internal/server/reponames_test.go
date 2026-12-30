package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSlugify(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"repo-tracker":            "repo-tracker",
		"Repo Tracker":            "repo-tracker",
		"  My  Project!! v2 ":     "my-project-v2",
		"central_repo.tracker":    "central_repo.tracker",
		"..":                      "repo",
		"日本語":                     "repo",
		"TransmissionScreensaver": "transmissionscreensaver",
	} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRepoSlugsAndRename(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	db := h.srv.DB
	mk := func(name string) int64 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		id, err := createRepo(ctx, tx, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	slug := func(id int64) string {
		var s string
		if err := db.QueryRow(`SELECT slug FROM repos WHERE id = ?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := mk("app"), mk("App")
	if slug(a) != "app" || slug(b) != "app-2" {
		t.Fatalf("slugs %q %q, want app, app-2", slug(a), slug(b))
	}

	web := h.login()
	noFollow := *web
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	location := func(path string) string {
		t.Helper()
		resp, err := noFollow.Get(h.http.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Header.Get("Location")
	}

	if page := h.get(web, "/repos/app-2"); !strings.Contains(page, "<h1>App</h1>") {
		t.Fatal("repo page by slug missing its name")
	}
	if got := location("/repos/" + itoa(a) + "?deleted=1"); got != "/repos/app?deleted=1" {
		t.Fatalf("numeric id redirects to %q", got)
	}

	// Renaming moves the page; the old slug and the automatic name survive.
	resp, err := web.PostForm(h.http.URL+"/repos/app-2/rename", url.Values{"name": {"Mobile Client"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Path != "/repos/mobile-client" {
		t.Fatalf("rename landed on %s", resp.Request.URL.Path)
	}
	var auto, title string
	db.QueryRow(`SELECT name, title FROM repos WHERE id = ?`, b).Scan(&auto, &title)
	if auto != "App" || title != "Mobile Client" {
		t.Fatalf("name %q title %q", auto, title)
	}
	if got := location("/repos/app-2"); got != "/repos/mobile-client" {
		t.Fatalf("old slug redirects to %q", got)
	}
	if labels, err := h.srv.repoLabels(ctx); err != nil || labels[b] != (repoLabel{"Mobile Client", "mobile-client"}) {
		t.Fatalf("labels %v %v", labels[b], err)
	}

	// A merged repo's slug and id lead to the project it joined, which takes
	// over the name the user gave it.
	tx, _ := db.BeginTx(ctx, nil)
	if err := mergeRepos(ctx, tx, a, []mergeCand{{id: b, reason: "test"}}); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if slug(a) != "mobile-client" {
		t.Fatalf("merged target slug %q", slug(a))
	}
	for _, p := range []string{"/repos/app", "/repos/app-2", "/repos/" + itoa(b)} {
		if got := location(p); got != "/repos/mobile-client" {
			t.Errorf("%s redirects to %q", p, got)
		}
	}

	// An empty name goes back to the automatic one.
	resp, err = web.PostForm(h.http.URL+"/repos/mobile-client/rename", url.Values{"name": {""}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Path != "/repos/app" {
		t.Fatalf("reset landed on %s", resp.Request.URL.Path)
	}
	if resp, err := web.Get(h.http.URL + "/repos/nope"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown slug: %v %v", resp.StatusCode, err)
	}
}

// Repos from before slugs get one when the server starts, oldest first.
func TestBackfillSlugs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	db := h.srv.DB
	for _, n := range []string{"notes", "Notes", "my repo"} {
		db.Exec(`INSERT INTO repos (name, created_at) VALUES (?, 0)`, n)
	}
	if _, err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var got []string
	rows, _ := db.Query(`SELECT slug FROM repos ORDER BY id`)
	for rows.Next() {
		var s string
		rows.Scan(&s)
		got = append(got, s)
	}
	rows.Close()
	if strings.Join(got, ",") != "notes,notes-2,my-repo" {
		t.Fatalf("slugs %v", got)
	}
}
