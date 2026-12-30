package server

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

type harness struct {
	t    *testing.T
	srv  *Server
	http *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), SecretKey: []byte("k")}
	if _, err := SetInitialAdminPassword(context.Background(), db, "", "pw"); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	return &harness{t: t, srv: s, http: hs}
}

func (h *harness) code() string { return h.codeFor(1) }

func (h *harness) codeFor(uid int64) string {
	h.t.Helper()
	c, _, err := h.srv.createEnrollCode(context.Background(), uid)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

type device struct {
	st   *agent.Store
	c    *agent.Collector
	cl   *agent.Client
	root string
}

func (h *harness) device(name string, level proto.PrivacyLevel) *device {
	return h.deviceFor(1, name, level)
}

func (h *harness) deviceFor(uid int64, name string, level proto.PrivacyLevel) *device {
	t := h.t
	t.Helper()
	st, err := agent.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := agent.Enroll(context.Background(), st, h.http.URL, strings.ToLower(h.codeFor(uid))); err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	if err := st.AddRoot(agent.Root{Path: root, Privacy: level}); err != nil {
		t.Fatal(err)
	}
	c, _ := agent.NewCollector(st)
	c.Resolve = nil
	cl, err := agent.ClientFromStore(st)
	if err != nil {
		t.Fatal(err)
	}
	return &device{st: st, c: c, cl: cl, root: root}
}

func (d *device) sync(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := agent.FullScan(ctx, d.st, d.c, true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.cl.Reconcile(ctx, d.st); err != nil {
		t.Fatal(err)
	}
	if _, err := d.cl.Flush(ctx, d.st); err != nil {
		t.Fatal(err)
	}
	if d.st.QueueDepth() != 0 {
		t.Fatalf("outbox not drained: %d", d.st.QueueDepth())
	}
}

func (h *harness) count(q string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.srv.DB.QueryRow(q, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) login() *http.Client {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.PostForm(h.http.URL+"/login", url.Values{"username": {"admin"}, "password": {"pw"}})
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return c
}

func (h *harness) get(c *http.Client, path string) string {
	h.t.Helper()
	resp, err := c.Get(h.http.URL + path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		h.t.Fatalf("GET %s: %d\n%s", path, resp.StatusCode, b)
	}
	return string(b)
}

func TestEndToEnd(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	laptop := h.device("laptop", proto.PrivacyPaths)
	desk := h.device("desk", proto.PrivacyMeta)

	// Same project on both machines (same remote), plus a GitHub+Gitea pair
	// that must merge, plus a local-only repo.
	a := fixtures.Clean(t, laptop.root, "shared")
	fixtures.Git(t, a, "remote", "add", "origin", "git@github.com:me/shared.git")
	fixtures.Write(t, filepath.Join(a, "wip.txt"), "uncommitted")
	b := fixtures.Clean(t, desk.root, "shared-copy")
	fixtures.Git(t, b, "remote", "add", "origin", "https://github.com/me/shared")

	gh := fixtures.Clean(t, laptop.root, "mirror-gh")
	fixtures.Git(t, gh, "remote", "add", "origin", "git@github.com:me/mirror.git")
	gt := fixtures.Clean(t, desk.root, "mirror-gitea")
	fixtures.Git(t, gt, "remote", "add", "origin", "https://git.home.lan/me/mirror.git")

	fixtures.Clean(t, laptop.root, "local-only")
	fixtures.Worktrees(t, laptop.root, "agentic")

	laptop.sync(t)
	desk.sync(t)

	if n := h.count(`SELECT COUNT(*) FROM devices`); n != 2 {
		t.Fatalf("devices %d", n)
	}
	// shared(2 checkouts) + mirror-gh + mirror-gitea + local-only + agentic(main + 3 wt)
	if n := h.count(`SELECT COUNT(*) FROM checkouts WHERE status = 'live'`); n != 9 {
		t.Fatalf("checkouts %d", n)
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name IN ('shared', 'shared-copy')`); n != 1 {
		t.Fatalf("same remote should be one repo, got %d", n)
	}
	if n := h.count(`SELECT COUNT(*) FROM checkouts WHERE name = 'shared' AND is_dirty = 1`); n != 1 {
		t.Fatal("dirty flag not set")
	}
	if n := h.count(`SELECT COUNT(*) FROM repo_refs`); n != 6 {
		t.Fatalf("repo_refs %d", n)
	}
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name LIKE 'agentic%'`); n != 1 {
		t.Fatalf("worktrees should share the main repo: %d", n)
	}
	// Same root commit but a different name and no remotes: not the same project.
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name IN ('agentic', 'local-only')`); n != 2 {
		t.Fatalf("unrelated remote-less repos merged on root commit alone: %d repos", n)
	}

	// A checkout that has both remotes merges the GitHub and Gitea repos.
	fixtures.Git(t, gh, "remote", "add", "home", "https://git.home.lan/me/mirror")
	laptop.sync(t)
	if n := h.count(`SELECT COUNT(DISTINCT repo_id) FROM checkouts WHERE name LIKE 'mirror-%'`); n != 1 {
		t.Fatalf("mirrors not merged: %d repos", n)
	}

	// Retrying an already-applied batch is harmless (seq check).
	items := []proto.IngestItem{{Seq: 1, Type: proto.ItemTombstone, Tombstone: &proto.Tombstone{CheckoutKey: "x", Reason: proto.TombDeleted}}}
	req := proto.IngestRequest{DeviceID: laptop.cl.DeviceID, Items: items}
	var resp proto.IngestResponse
	if err := postJSON(laptop.cl, proto.PathIngest, req, &resp); err != nil || resp.AckSeq != 1 {
		t.Fatalf("replay: %v %+v", err, resp)
	}

	// Server loses a checkout (simulated): reconcile asks for it again.
	if _, err := h.srv.DB.Exec(`DELETE FROM checkouts WHERE name = 'local-only'`); err != nil {
		t.Fatal(err)
	}
	laptop.sync(t)
	if n := h.count(`SELECT COUNT(*) FROM checkouts WHERE name = 'local-only' AND status = 'live'`); n != 1 {
		t.Fatal("reconcile did not restore the checkout")
	}

	// History records the change when work is committed.
	fixtures.Git(t, a, "add", ".")
	fixtures.Git(t, a, "commit", "-qm", "wip")
	laptop.sync(t)
	if n := h.count(`SELECT COUNT(*) FROM checkout_events WHERE summary LIKE '%untracked 1 → 0%'`); n != 1 {
		t.Fatal("history event missing")
	}

	// Revoked devices are rejected.
	if _, err := h.srv.DB.Exec(`UPDATE devices SET revoked_at = 1 WHERE id = ?`, desk.cl.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := desk.cl.Heartbeat(context.Background(), desk.st, nil); err == nil {
		t.Fatal("revoked device accepted")
	}

	// Enrollment codes are single use.
	c := h.code()
	st2, _ := agent.OpenStore(t.TempDir())
	defer st2.Close()
	if _, err := agent.Enroll(context.Background(), st2, h.http.URL, c); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Enroll(context.Background(), st2, h.http.URL, c); err == nil {
		t.Fatal("code reused")
	}

	// Pages render.
	web := h.login()
	dash := h.get(web, "/")
	for _, want := range []string{"shared", "mirror", "agentic", "local-only"} {
		if !strings.Contains(dash, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// Problems are called out by device in one list, not as device columns.
	if !strings.Contains(dash, `class="dev"`) || !strings.Contains(dash, "dir missing") {
		t.Error("dashboard does not call out the device with the missing worktree")
	}
	if strings.Contains(dash, "<th") {
		t.Error("dashboard still lays devices out as table columns")
	}
	var repoID int64
	h.srv.DB.QueryRow(`SELECT repo_id FROM checkouts WHERE name = 'agentic'`).Scan(&repoID)
	page := h.get(web, "/repos/"+itoa(repoID))
	for _, want := range []string{"claude/fix-login", "worktree", "dir missing"} {
		if !strings.Contains(page, want) {
			t.Errorf("repo page missing %q", want)
		}
	}
	shared := h.get(web, "/repos/"+itoa(h.repoOf(t, "shared")))
	if !strings.Contains(shared, "Pushed to each remote") || !strings.Contains(shared, `class="dev"`) || strings.Contains(shared, "<th") {
		t.Error("repo page should list each remote and call out devices by name, not a device table")
	}
	// The commit graph joins both copies' commits; messages only from the
	// copy at privacy level paths (laptop), and its branch names the devices.
	if !strings.Contains(shared, "Commit graph") || !strings.Contains(shared, `class="ref ref-current"`) ||
		!strings.Contains(shared, "main · ") {
		t.Error("repo page missing the commit graph or its branch labels")
	}
	if !strings.Contains(shared, `<span class="subj" title="initial">initial</span>`) {
		t.Error("commit graph missing the laptop copy's commit message")
	}
	if n := h.count(`SELECT COUNT(*) FROM repo_refs r JOIN checkouts c ON c.device_id = r.device_id AND c.key = r.checkout_key
		WHERE c.name = 'shared-copy' AND r.graph LIKE '%"oid"%' AND r.graph NOT LIKE '%subject%'`); n != 1 {
		t.Error("desk (privacy meta) should send a graph without commit messages")
	}
	h.get(web, "/devices")

	// Not logged in: redirected to login.
	noJar := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, _ := noJar.Get(h.http.URL + "/")
	if r.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauthenticated dashboard: %d", r.StatusCode)
	}
}

func TestHintLongPoll(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("x", proto.PrivacyMeta)
	go func() {
		time.Sleep(100 * time.Millisecond)
		h.srv.Hub.Hint(d.cl.DeviceID, proto.Hint{All: true})
	}()
	hint, err := d.cl.WaitHint(context.Background())
	if err != nil || hint == nil || !hint.All {
		t.Fatalf("hint: %+v %v", hint, err)
	}
}

func postJSON(c *agent.Client, path string, in, out any) error {
	return agent.PostForTest(c, path, in, out)
}

func (h *harness) repoOf(t *testing.T, checkout string) int64 {
	t.Helper()
	var id int64
	if err := h.srv.DB.QueryRow(`SELECT repo_id FROM checkouts WHERE name = ?`, checkout).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// /version reports the newest database migration, so a deploy can be checked
// without logging in.
func TestVersionReportsMigration(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	names, _ := fs.Glob(migrationsFS, "migrations/*.sql")
	slices.Sort(names)
	want := strings.TrimPrefix(names[len(names)-1], "migrations/")
	resp, err := http.Get(h.http.URL + "/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v struct {
		DBMigration  string `json:"db_migration"`
		DBMigrations int    `json:"db_migrations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.DBMigration != want || v.DBMigrations != len(names) {
		t.Errorf("version: %+v, want %s of %d", v, want, len(names))
	}
}
