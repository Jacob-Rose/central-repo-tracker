package server

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestSortRepos(t *testing.T) {
	t.Parallel()
	co := func(act, committed int64) *Checkout {
		return &Checkout{LastAct: act, Refs: []proto.Branch{{Name: "main", CommittedAt: committed}}}
	}
	a := &Repo{Name: "alpha", CreatedAt: 30, Count: 1, Checkouts: []*Checkout{co(100, 50)}}
	b := &Repo{Name: "Bravo", CreatedAt: 10, Count: 2, Severity: SevAlert, Checkouts: []*Checkout{co(10, 5), co(20, 5)}}
	c := &Repo{Name: "charlie", CreatedAt: 20, Forge: []ForgeRepo{{PushedAt: 200}}} // forge only
	names := func(rs []*Repo) string {
		var s []string
		for _, r := range rs {
			s = append(s, r.Name)
		}
		return strings.Join(s, ",")
	}
	for key, want := range map[string]string{
		"attention": "Bravo,alpha,charlie",
		"commit":    "charlie,alpha,Bravo",
		"active":    "alpha,Bravo,charlie",
		"name":      "alpha,Bravo,charlie",
		"added":     "alpha,charlie,Bravo",
		"copies":    "Bravo,alpha,charlie",
		"bogus":     "Bravo,alpha,charlie",
	} {
		rs := []*Repo{c, a, b}
		sortRepos(rs, key)
		if got := names(rs); got != want {
			t.Errorf("sort %s: %s, want %s", key, got, want)
		}
	}
}

func TestArchiveRepo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	ctx := context.Background()

	// Two repos; one has old uncommitted work, which raises an attention item.
	fixtures.Clean(t, d.root, "keeper")
	old := fixtures.Clean(t, d.root, "old-work")
	f := filepath.Join(old, "draft.md")
	fixtures.Write(t, f, "draft")
	past := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(f, past, past)
	d.sync(t)
	h.srv.runRules(ctx)
	if _, ok := openItems(t, h)["dirty_long"]; !ok {
		t.Fatal("expected a dirty_long item before archiving")
	}

	web := h.login()
	dash := func(path string) string {
		t.Helper()
		return h.get(web, path)
	}
	if page := dash("/"); !strings.Contains(page, ">old-work<") || strings.Contains(page, "?show=archived") {
		t.Fatal("dashboard should list old-work and no Archived filter yet")
	}

	slug := ""
	h.srv.DB.QueryRow(`SELECT slug FROM repos WHERE id = ?`, h.repoOf(t, "old-work")).Scan(&slug)
	resp, err := web.PostForm(h.http.URL+"/repos/"+slug+"/archive", url.Values{"archive": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive: %s", resp.Status)
	}

	page := dash("/")
	if strings.Contains(page, ">old-work<") || !strings.Contains(page, ">keeper<") {
		t.Fatal("archived repo still on the dashboard, or the other one is gone")
	}
	if !strings.Contains(page, "?show=archived") {
		t.Fatal("Archived filter missing")
	}
	if page := dash("/?show=archived"); !strings.Contains(page, ">old-work<") || strings.Contains(page, ">keeper<") {
		t.Fatal("Archived filter should show only archived repos")
	}
	if page := dash("/repos/" + slug); !strings.Contains(page, "Unarchive") {
		t.Fatal("repo page should offer Unarchive")
	}

	h.srv.runRules(ctx)
	if _, ok := openItems(t, h)["dirty_long"]; ok {
		t.Fatal("archived repo still raises attention items")
	}

	resp, err = web.PostForm(h.http.URL+"/repos/"+slug+"/archive", url.Values{"archive": {"0"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if page := dash("/"); !strings.Contains(page, ">old-work<") {
		t.Fatal("unarchived repo not back on the dashboard")
	}
}

func TestDashboardSortRemembered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	fixtures.Clean(t, d.root, "zulu")
	fixtures.Clean(t, d.root, "alpha")
	d.sync(t)
	web := h.login()
	order := func(page string) bool { return strings.Index(page, ">alpha<") < strings.Index(page, ">zulu<") }

	if page := h.get(web, "/"); !strings.Contains(page, `value="commit" selected`) {
		t.Fatal("latest commit is not the default sort")
	}
	page := h.get(web, "/?sort=name")
	if !order(page) || !strings.Contains(page, `value="name" selected`) {
		t.Fatal("name sort not applied")
	}
	// Remembered without the parameter.
	if page := h.get(web, "/"); !strings.Contains(page, `value="name" selected`) {
		t.Fatal("sort not remembered")
	}
	// Another tab's live refresh keeps its own order, and the remembered one.
	req, _ := http.NewRequest("GET", h.http.URL+"/?sort=copies", nil)
	req.Header.Set("X-Live", "1")
	resp, err := web.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `value="copies" selected`) {
		t.Fatal("live refresh lost its tab's sort")
	}
	if page := h.get(web, "/"); !strings.Contains(page, `value="name" selected`) {
		t.Fatal("a live refresh changed the remembered sort")
	}
}

// The archive migration archives, once, projects that every forge has
// archived and no device holds; later forge changes leave the status alone.
func TestArchiveMigrationFromForges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	db := h.srv.DB
	d := h.device("laptop", proto.PrivacyMeta)
	fixtures.Clean(t, d.root, "held")
	d.sync(t)

	// Back to before 0011.
	if _, err := db.Exec(`ALTER TABLE repos DROP COLUMN archived_at`); err != nil {
		t.Fatal(err)
	}
	db.Exec(`DELETE FROM schema_migrations WHERE name = '0011_repo_archive.sql'`)

	res, _ := db.Exec(`INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at) VALUES ('github', 'https://github.com', 'github.com', 'me', x'', 0)`)
	acc, _ := res.LastInsertId()
	forge := func(repo int64, full string, archived int) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, archived)
			VALUES (?, ?, ?, ?, '', ?)`, acc, repo, full, "github.com/"+full, archived); err != nil {
			t.Fatal(err)
		}
	}
	repo := func(name string) int64 {
		res, _ := db.Exec(`INSERT INTO repos (name, created_at) VALUES (?, 0)`, name)
		id, _ := res.LastInsertId()
		return id
	}
	gone, mixed, live := repo("gone"), repo("mixed"), repo("live")
	forge(gone, "me/gone", 1)
	forge(mixed, "me/mixed-a", 1)
	forge(mixed, "me/mixed-b", 0)
	forge(live, "me/live", 0)
	forge(h.repoOf(t, "held"), "me/held", 1) // archived on the forge, but on a device

	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	archived := func(id int64) bool {
		var at int64
		db.QueryRow(`SELECT archived_at FROM repos WHERE id = ?`, id).Scan(&at)
		return at != 0
	}
	if !archived(gone) {
		t.Error("repo archived on every forge was not archived")
	}
	if archived(mixed) || archived(live) || archived(h.repoOf(t, "held")) {
		t.Error("archived a repo that is live on a forge or held on a device")
	}

	// Only once: unarchiving sticks through later migrations.
	db.Exec(`UPDATE repos SET archived_at = 0 WHERE id = ?`, gone)
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if archived(gone) {
		t.Error("migration archived again")
	}
}
