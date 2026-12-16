package server

import (
	"context"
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
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	fixtures.Clean(t, d.root, "zulu")
	fixtures.Clean(t, d.root, "alpha")
	d.sync(t)
	web := h.login()
	order := func(page string) bool { return strings.Index(page, ">alpha<") < strings.Index(page, ">zulu<") }

	page := h.get(web, "/?sort=name")
	if !order(page) || !strings.Contains(page, `value="name" selected`) {
		t.Fatal("name sort not applied")
	}
	// Remembered without the parameter.
	if page := h.get(web, "/"); !strings.Contains(page, `value="name" selected`) {
		t.Fatal("sort not remembered")
	}
}
