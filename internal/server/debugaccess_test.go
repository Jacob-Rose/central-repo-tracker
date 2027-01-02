package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// debugFixture is a server with one of every kind of secret in it, a device
// with a checkout, a forge account and a read token.
type debugFixture struct {
	h       *harness
	web     *http.Client // admin session
	token   string
	tokenID int64
	secrets map[string]string // name → value that must never be served
	repoID  int64
}

func newDebugFixture(t *testing.T) *debugFixture {
	h := newHarness(t)
	const adminPW = "admin-password-5b1f0c"
	if err := setPassword(context.Background(), h.srv.DB, 1, hashPassword(adminPW), false); err != nil {
		t.Fatal(err)
	}
	h.srv.SecretKey = []byte("secret-key-9d2e4a7c")
	ctx := context.Background()
	f := &debugFixture{h: h, secrets: map[string]string{}}

	dev := h.device("laptop", proto.PrivacyMeta)
	a := fixtures.Clean(t, dev.root, "app")
	fixtures.Git(t, a, "remote", "add", "origin", "git@github.com:me/app.git")
	dev.sync(t)
	f.repoID = h.repoOf(t, "app")

	for k, v := range map[string]string{
		"webhook_secret": "whsec-41a7c0", "ci_token": "citok-77e2b9", "ntfy_url": "https://ntfy.example/topic-c3d9",
	} {
		if err := setSetting(ctx, h.srv.DB, k, v); err != nil {
			t.Fatal(err)
		}
		f.secrets[k] = v
	}
	f.secrets["user ntfy_url"] = "https://ntfy.example/topic-user-88aa"
	if err := setUserSetting(ctx, h.srv.DB, 1, "ntfy_url", f.secrets["user ntfy_url"]); err != nil {
		t.Fatal(err)
	}
	var pwHash string
	h.srv.DB.QueryRow(`SELECT password_hash FROM users WHERE id = 1`).Scan(&pwHash)
	f.secrets["password hash"] = pwHash
	accID := h.addForge(t, "github", "https://github.example", "forge-token-e81f")
	var enc []byte
	h.srv.DB.QueryRow(`SELECT token_enc FROM forge_accounts WHERE id = ?`, accID).Scan(&enc)
	f.secrets["token_enc hex"] = hex.EncodeToString(enc)
	f.secrets["token_enc base64"] = base64.StdEncoding.EncodeToString(enc)
	f.secrets["forge token"] = "forge-token-e81f"
	f.secrets["admin password"] = adminPW
	f.secrets["secret key"] = string(h.srv.SecretKey)
	var devHash string
	h.srv.DB.QueryRow(`SELECT token_hash FROM devices LIMIT 1`).Scan(&devHash)
	f.secrets["device token hash"] = devHash

	totp, _ := h.srv.sealFor(sealTOTP, "TOTPSECRET234567")
	for _, q := range []string{`INSERT INTO user_recovery_codes (user_id, code_hash) VALUES (1, 'recovery-hash-5c1d')`,
		`INSERT INTO login_steps (token_hash, user_id, expires_at) VALUES ('step-hash-90ab', 1, 9999999999)`} {
		if _, err := h.srv.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.srv.DB.Exec(`INSERT INTO user_totp (user_id, secret_enc) VALUES (1, ?)`, totp); err != nil {
		t.Fatal(err)
	}
	f.secrets["recovery code hash"], f.secrets["login step hash"] = "recovery-hash-5c1d", "step-hash-90ab"
	f.secrets["two-factor secret"], f.secrets["two-factor secret hex"] = "TOTPSECRET234567", hex.EncodeToString(totp)

	h.code() // an open enroll code
	var codeHash string
	h.srv.DB.QueryRow(`SELECT code_hash FROM enroll_codes LIMIT 1`).Scan(&codeHash)
	f.secrets["enroll code hash"] = codeHash

	jar, _ := cookiejar.New(nil)
	f.web = &http.Client{Jar: jar}
	if resp, err := f.web.PostForm(h.http.URL+"/login", url.Values{"username": {"admin"}, "password": {adminPW}}); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	var sessHash string
	h.srv.DB.QueryRow(`SELECT token_hash FROM sessions LIMIT 1`).Scan(&sessHash)
	f.secrets["session hash"] = sessHash

	// Create the read token the way a user does: Account → Create token.
	resp, err := f.web.PostForm(h.http.URL+"/account/tokens", url.Values{"name": {"claude debugging"}, "expires": {"7"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	f.token = regexp.MustCompile(`rtr_[0-9a-f]{64}`).FindString(string(body))
	if f.token == "" || !strings.Contains(string(body), "It can't change anything.") {
		t.Fatalf("token not shown once after create:\n%s", body)
	}
	f.secrets["read token"] = f.token
	f.secrets["read token hash"] = hashToken(f.token)
	h.srv.DB.QueryRow(`SELECT id FROM api_tokens WHERE token_hash = ?`, hashToken(f.token)).Scan(&f.tokenID)
	var exp int64
	h.srv.DB.QueryRow(`SELECT expires_at FROM api_tokens WHERE id = ?`, f.tokenID).Scan(&exp)
	if d := time.Until(time.Unix(exp, 0)); d < 6*24*time.Hour || d > 8*24*time.Hour {
		t.Fatalf("7-day token expires in %v", d)
	}
	return f
}

func (f *debugFixture) do(t *testing.T, method, path, tok string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, f.h.http.URL+path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// getRoutes are every GET route that takes a read token, with real ids.
func (f *debugFixture) getRoutes() []string {
	id := itoa(f.repoID)
	var slug string
	_ = f.h.srv.DB.QueryRow(`SELECT slug FROM repos WHERE id = ?`, f.repoID).Scan(&slug)
	return []string{"/", "/repos/" + slug, "/repos/" + slug + "?deleted=1", "/repos/" + slug + "/graph?graph_rows=120", "/devices", "/agents", "/attention",
		"/attention?all=1", "/forges", "/settings", "/api/v1/status", "/api/v1/export", "/api/v1/export?repo=" + id,
		"/api/v1/repos/" + id + "/explain", "/api/v1/logs", "/api/v1/export/db",
		"/api/v1/repos?archived=1", "/api/v1/repos/" + slug, "/api/v1/repos/" + id + "?deleted=1", "/api/v1/checkouts?files=1&deleted=1",
		"/api/v1/attention?resolved=1&dismissed=1", "/api/v1/activity?since=0"}
}

func TestReadTokenReadsPagesAndAPI(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	for _, p := range f.getRoutes() {
		resp, body := f.do(t, "GET", p, f.token)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s with read token: %d\n%s", p, resp.StatusCode, body)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("GET %s: Cache-Control %q", p, cc)
		}
	}
	// HEAD works too.
	if resp, _ := f.do(t, "HEAD", "/api/v1/status", f.token); resp.StatusCode != 200 {
		t.Fatalf("HEAD: %d", resp.StatusCode)
	}
	// The repo page is the same HTML the admin sees.
	_, page := f.do(t, "GET", "/repos/app", f.token)
	if !bytes.Contains(page, []byte("app")) {
		t.Fatalf("repo page missing repo name")
	}
	// The event stream answers.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", f.h.http.URL+"/ui/events", nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ui/events: %v %v", err, resp)
	}
	resp.Body.Close()
}

// Stop ends open event streams, so http.Server.Shutdown doesn't wait out its
// timeout on them.
func TestStopEndsEventStream(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	req, _ := http.NewRequest("GET", f.h.http.URL+"/ui/events", nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ui/events: %v %v", err, resp)
	}
	defer resp.Body.Close()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, resp.Body); done <- err }()
	f.h.srv.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream ended with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event stream still open after Stop")
	}
}

// Security 1: a read token reaches no POST route; every POST with one is 403.
func TestReadTokenRefusedOnEveryPOST(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	protoPaths := map[string]string{"PathEnroll": proto.PathEnroll, "PathIngest": proto.PathIngest,
		"PathReconcile": proto.PathReconcile, "PathHeartbeat": proto.PathHeartbeat, "PathEvents": proto.PathEvents}
	var routes []string
	for _, m := range regexp.MustCompile(`HandleFunc\("POST (/[^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		routes = append(routes, m[1])
	}
	for _, m := range regexp.MustCompile(`HandleFunc\("POST "\+proto\.(\w+)`).FindAllStringSubmatch(string(src), -1) {
		p, ok := protoPaths[m[1]]
		if !ok {
			t.Fatalf("add proto.%s to this test", m[1])
		}
		routes = append(routes, p)
	}
	if !slices.Contains(routes, "/forges/{id}/aliases") {
		t.Fatalf("alias routes not found in server.go: %v", routes)
	}
	if len(routes) < 15 {
		t.Fatalf("found only %d POST routes in server.go: %v", len(routes), routes)
	}
	before := dbChecksum(t, f.h.srv.DB)
	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		for _, rt := range routes {
			p := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(rt, "1")
			p = strings.ReplaceAll(p, "{$}", "")
			resp, body := f.do(t, method, p, f.token)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s with read token: %d %s", method, p, resp.StatusCode, body)
			}
		}
	}
	// Even with an admin session alongside, a bearer read token can't write.
	req, _ := http.NewRequest("POST", f.h.http.URL+"/forges/1/delete", nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.web.Do(req)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST with session + read token: %v %v", err, resp.StatusCode)
	}
	resp.Body.Close()
	if after := dbChecksum(t, f.h.srv.DB); after != before {
		t.Fatalf("POSTs with a read token changed the database")
	}
	if n := f.h.count(`SELECT COUNT(*) FROM forge_accounts`); n != 1 {
		t.Fatalf("forge deleted")
	}
}

// Security 2: revoked and expired tokens fail at once (no caching).
func TestReadTokenRevokeAndExpiry(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	if resp, _ := f.do(t, "GET", "/api/v1/status", f.token); resp.StatusCode != 200 {
		t.Fatalf("fresh token: %d", resp.StatusCode)
	}
	// Revoke through the UI.
	resp, err := f.web.PostForm(f.h.http.URL+"/account/tokens/"+itoa(f.tokenID)+"/revoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, p := range []string{"/api/v1/status", "/", "/settings"} {
		resp, body := f.do(t, "GET", p, f.token)
		if resp.StatusCode != 401 || !json.Valid(body) {
			t.Fatalf("revoked token on %s: %d %s", p, resp.StatusCode, body)
		}
	}
	// Expired.
	tok := readTokenPrefix + randomToken(32)
	f.h.srv.DB.Exec(`INSERT INTO api_tokens (name, token_hash, scope, created_at, expires_at, user_id) VALUES ('x', ?, 'read', 0, ?, 1)`,
		hashToken(tok), time.Now().Add(time.Hour).Unix())
	if resp, _ := f.do(t, "GET", "/api/v1/status", tok); resp.StatusCode != 200 {
		t.Fatalf("valid token: %d", resp.StatusCode)
	}
	f.h.srv.DB.Exec(`UPDATE api_tokens SET expires_at = ? WHERE token_hash = ?`, time.Now().Add(-time.Second).Unix(), hashToken(tok))
	if resp, _ := f.do(t, "GET", "/api/v1/status", tok); resp.StatusCode != 401 {
		t.Fatalf("expired token: %d", resp.StatusCode)
	}
	// Garbage, a device token, and nothing at all.
	for _, bad := range []string{"rtr_nope", "nope", ""} {
		resp, body := f.do(t, "GET", "/api/v1/export", bad)
		if resp.StatusCode != 401 || !json.Valid(body) {
			t.Fatalf("token %q on /api: %d %s", bad, resp.StatusCode, body)
		}
	}
	// No auth on a page still redirects to login.
	if resp, _ := f.do(t, "GET", "/repos/1", ""); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous page: %d", resp.StatusCode)
	}
}

// Security 3: nothing served to a read token contains a secret.
func TestReadTokenSeesNoSecrets(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	for _, p := range f.getRoutes() {
		_, body := f.do(t, "GET", p, f.token)
		for name, v := range f.secrets {
			if v != "" && bytes.Contains(body, []byte(v)) {
				t.Errorf("GET %s serves the %s", p, name)
			}
		}
		if p != "/api/v1/export/db" && bytes.Contains(body, []byte(`"token_enc"`)) {
			t.Errorf("GET %s has a token_enc field", p)
		}
	}
	// The settings page shows secrets as set, and no token list or form.
	_, page := f.do(t, "GET", "/settings", f.token)
	for _, bad := range []string{"/account/tokens", "claude debugging", "Create token"} {
		if bytes.Contains(page, []byte(bad)) {
			t.Errorf("read-only settings page shows %q", bad)
		}
	}
	if !bytes.Contains(page, []byte(`value="set"`)) {
		t.Errorf("secrets not shown as set")
	}
	// The admin still sees them.
	if !strings.Contains(f.h.get(f.web, "/account"), "claude debugging") {
		t.Errorf("account page lacks the token list")
	}
	// Status reports secrets as set, from the db.
	_, b := f.do(t, "GET", "/api/v1/status", f.token)
	var st struct {
		Settings map[string]struct{ Value, Source string }
	}
	json.Unmarshal(b, &st)
	if s := st.Settings["ci_token"]; s.Value != "set" || s.Source != "db" {
		t.Errorf("ci_token in status: %+v", s)
	}
	if s := st.Settings["dirty_warn_days"]; s.Value != "3" || s.Source != "default" {
		t.Errorf("dirty_warn_days in status: %+v", s)
	}
}

// The sanitized copy has no secret rows or bytes, and still opens.
func TestExportDBSanitized(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	resp, body := f.do(t, "GET", "/api/v1/export/db", f.token)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/vnd.sqlite3" ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), "rtd-sanitized-") {
		t.Fatalf("export/db: %d %v", resp.StatusCode, resp.Header)
	}
	for name, v := range f.secrets {
		if bytes.Contains(body, []byte(v)) {
			t.Errorf("sanitized db contains the %s", name)
		}
	}
	var enc []byte
	f.h.srv.DB.QueryRow(`SELECT token_enc FROM forge_accounts`).Scan(&enc)
	if bytes.Contains(body, enc) {
		t.Errorf("sanitized db contains token_enc bytes")
	}
	path := filepath.Join(t.TempDir(), "copy.db")
	os.WriteFile(path, body, 0o600)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM sessions`:                                                                                             0,
		`SELECT COUNT(*) FROM enroll_codes`:                                                                                         0,
		`SELECT COUNT(*) FROM api_tokens`:                                                                                           0,
		`SELECT COUNT(*) FROM forge_accounts WHERE length(token_enc) > 0`:                                                           0,
		`SELECT COUNT(*) FROM devices WHERE token_hash NOT LIKE 'scrubbed-%'`:                                                       0,
		`SELECT COUNT(*) FROM settings WHERE k IN ('webhook_secret', 'ci_token', 'ntfy_url') AND v != ''`:                           0,
		`SELECT COUNT(*) FROM users WHERE password_hash != ''`:                                                                      0,
		`SELECT COUNT(*) FROM user_tokens`:                                                                                          0,
		`SELECT (SELECT COUNT(*) FROM user_totp) + (SELECT COUNT(*) FROM user_recovery_codes) + (SELECT COUNT(*) FROM login_steps)`: 0,
		`SELECT COUNT(*) FROM user_settings`:                                                                                        0,
		`SELECT COUNT(*) FROM checkouts`:                                                                                            1,
	} {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Errorf("%s = %d (%v), want %d", q, n, err, want)
		}
	}
	// Replay: the copy migrates and serves on a fresh server.
	data := filepath.Dir(path)
	os.Rename(path, filepath.Join(data, "rtd.db"))
	rdb, err := OpenDB(data)
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if _, err := Migrate(context.Background(), rdb); err != nil {
		t.Fatal(err)
	}
	if name, err := SetInitialAdminPassword(context.Background(), rdb, "", "local"); err != nil || name != "admin" {
		t.Fatalf("replay password: %q %v", name, err)
	}
}

// Security 4: GET handlers change nothing (beyond the token's last-used
// time, which dbChecksum leaves out).
func TestReadTokenGETsChangeNothing(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	before := dbChecksum(t, f.h.srv.DB)
	for _, c := range []struct {
		name string
		tok  string
		cl   *http.Client
	}{{"token", f.token, nil}, {"session", "", f.web}} {
		for _, p := range append(f.getRoutes(), "/login", "/healthz", "/version", "/setup/x") {
			if c.cl != nil {
				f.h.get(c.cl, p)
			} else {
				f.do(t, "GET", p, c.tok)
			}
		}
	}
	if after := dbChecksum(t, f.h.srv.DB); after != before {
		t.Fatalf("a GET changed the database")
	}
	var used int64
	f.h.srv.DB.QueryRow(`SELECT last_used_at FROM api_tokens WHERE id = ?`, f.tokenID).Scan(&used)
	if used == 0 {
		t.Fatalf("last_used_at not recorded")
	}
}

// dbChecksum hashes every row of every table, except api_tokens' last-used
// columns.
func dbChecksum(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	h := sha256.New()
	for _, tb := range tables {
		q := `SELECT * FROM ` + quoteIdent(tb) + ` ORDER BY rowid`
		if tb == "api_tokens" {
			q = `SELECT id, name, token_hash, scope, created_at, expires_at, revoked_at FROM api_tokens ORDER BY id`
		}
		r, err := db.Query(q)
		if err != nil {
			r, err = db.Query(`SELECT * FROM ` + quoteIdent(tb)) // WITHOUT ROWID tables
			if err != nil {
				t.Fatal(err)
			}
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			r.Scan(ptrs...)
			fmt.Fprintf(h, "%s:%v\n", tb, vals)
		}
		r.Close()
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestExportGenericAndFiltered(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	_, b := f.do(t, "GET", "/api/v1/export", f.token)
	var out struct {
		Tables map[string][]map[string]any
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"repos", "checkouts", "repo_refs", "repo_merges", "forge_accounts", "settings", "devices", "checkout_history"} {
		if _, ok := out.Tables[want]; !ok {
			t.Errorf("export lacks %s", want)
		}
	}
	for _, deny := range []string{"sessions", "enroll_codes", "api_tokens", "user_tokens", "user_settings"} {
		if _, ok := out.Tables[deny]; ok {
			t.Errorf("export has %s", deny)
		}
	}
	if co := out.Tables["checkouts"]; len(co) != 1 || co[0]["state"] == nil {
		t.Fatalf("checkouts: %v", co)
	} else if _, ok := co[0]["state"].(map[string]any); !ok {
		t.Errorf("checkouts.state not parsed: %T", co[0]["state"])
	}
	if h := out.Tables["checkout_history"]; len(h) > 0 {
		if _, ok := h[0]["fp"]; ok {
			t.Errorf("checkout_history exports fingerprints")
		}
	}
	// Filtered to a repo that doesn't exist: no repo rows, still the tables.
	_, b = f.do(t, "GET", "/api/v1/export?repo=999999", f.token)
	out.Tables = nil
	json.Unmarshal(b, &out)
	if len(out.Tables["repos"]) != 0 || len(out.Tables["checkouts"]) != 0 || len(out.Tables["repo_refs"]) != 0 {
		t.Errorf("repo filter leaks rows: %d repos, %d checkouts", len(out.Tables["repos"]), len(out.Tables["checkouts"]))
	}
}

// Merges are logged with why, and explain shows them.
func TestMergeLogAndExplain(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	h := f.h
	desk := h.device("desktop", proto.PrivacyMeta)
	gt := fixtures.Clean(t, desk.root, "other")
	fixtures.Git(t, gt, "remote", "add", "origin", "https://git.home.lan/me/other")
	desk.sync(t)
	other := h.repoOf(t, "other")
	if other == f.repoID {
		t.Fatal("unrelated repos merged")
	}
	fixtures.Git(t, gt, "remote", "add", "gh", "git@github.com:me/app.git")
	desk.sync(t)
	var reason, detail string
	if err := h.srv.DB.QueryRow(`SELECT reason, detail FROM repo_merges`).Scan(&reason, &detail); err != nil {
		t.Fatalf("no merge logged: %v", err)
	}
	if reason != "remote_url" || detail == "" {
		t.Fatalf("merge logged as %q %q", reason, detail)
	}
	kept := h.repoOf(t, "other")
	_, b := f.do(t, "GET", "/api/v1/repos/"+itoa(kept)+"/explain", f.token)
	var ex struct {
		Identities []map[string]any
		Checkouts  []struct {
			DeviceName string `json:"device_name"`
			Remotes    []struct {
				URL      string
				Key      string `json:"canonical_key"`
				Identity *int64 `json:"identity_repo"`
			}
		}
		Merges []map[string]any
	}
	if err := json.Unmarshal(b, &ex); err != nil {
		t.Fatal(err)
	}
	if len(ex.Checkouts) != 2 || len(ex.Merges) != 1 || len(ex.Identities) < 2 {
		t.Fatalf("explain: %s", b)
	}
	for _, c := range ex.Checkouts {
		for _, r := range c.Remotes {
			if r.Key != r.URL {
				t.Errorf("%s remote %s: canonical key %q", c.DeviceName, r.URL, r.Key)
			}
			if r.Identity == nil || *r.Identity != kept {
				t.Errorf("%s remote %s identity %v", c.DeviceName, r.URL, r.Identity)
			}
		}
	}
	// The folded-away id says where it went.
	gone := f.repoID
	if gone == kept {
		gone = other
	}
	resp, b := f.do(t, "GET", "/api/v1/repos/"+itoa(gone)+"/explain", f.token)
	if resp.StatusCode != 404 || !strings.Contains(string(b), "merged_into") {
		t.Fatalf("explain merged repo: %d %s", resp.StatusCode, b)
	}
}

func TestLogRingRedactsAndFilters(t *testing.T) {
	t.Parallel()
	ring := NewLogRing(3)
	var out bytes.Buffer
	log := slog.New(NewTeeHandler(slog.NewTextHandler(&out, nil), ring))
	ring.Redact("hunter2")
	log.Info("password is hunter2", "pw", "hunter2")
	log.With("job", "x").Warn("careful", "n", 3)
	log.Error("boom")
	log.Debug("not enabled")
	log.Info("fourth")
	if !strings.Contains(out.String(), "hunter2") {
		t.Fatalf("stdout should be unchanged")
	}
	all := ring.Records(time.Time{}, slog.LevelDebug, 0)
	if len(all) != 3 || all[0].Msg != "careful" || all[2].Msg != "fourth" {
		t.Fatalf("ring: %+v", all)
	}
	if all[0].Attrs["job"] != "x" || all[0].Attrs["n"] != int64(3) {
		t.Fatalf("attrs: %+v", all[0].Attrs)
	}
	if w := ring.Records(time.Time{}, slog.LevelWarn, 0); len(w) != 2 {
		t.Fatalf("warn+: %+v", w)
	}
	if l := ring.Records(time.Time{}, slog.LevelDebug, 1); len(l) != 1 || l[0].Msg != "fourth" {
		t.Fatalf("limit: %+v", l)
	}
	ring2 := NewLogRing(10)
	slog.New(NewTeeHandler(slog.NewTextHandler(io.Discard, nil), ring2)).Info("generated password: hunter2")
	ring2.Redact("hunter2") // only applies from now on…
	slog.New(NewTeeHandler(slog.NewTextHandler(io.Discard, nil), ring)).Info("pw hunter2")
	for _, r := range ring.Records(time.Time{}, slog.LevelDebug, 0) {
		if strings.Contains(r.Msg, "hunter2") || r.Attrs["pw"] == "hunter2" {
			t.Fatalf("not redacted: %+v", r)
		}
	}
}

func TestLogsEndpoint(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	ring := NewLogRing(LogRingSize)
	f.h.srv.Logs = ring
	f.h.srv.Log = slog.New(NewTeeHandler(slog.NewTextHandler(io.Discard, nil), ring))
	f.do(t, "GET", "/api/v1/status", f.token)
	_, b := f.do(t, "GET", "/api/v1/logs?level=info&since=0&limit=50", f.token)
	if !strings.Contains(string(b), "api token used") {
		t.Fatalf("logs: %s", b)
	}
	if strings.Contains(string(b), f.token) {
		t.Fatalf("token logged")
	}
	if resp, _ := f.do(t, "GET", "/api/v1/logs?level=loud", f.token); resp.StatusCode != 400 {
		t.Fatalf("bad level: %d", resp.StatusCode)
	}
}

func TestOfflineSkipsForgesNotifyBackup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	ff := newFakeForge(t)
	h.srv.Offline = true
	h.srv.DataDir = t.TempDir()
	h.srv.syncAccountLogged(ctx, h.addForge(t, "github", ff.ts.URL, "gh-token"))
	h.srv.pollForges(ctx)
	h.srv.runCompares(ctx)
	h.srv.dailyBackup(ctx)
	if n := ff.calls.Load(); n != 0 {
		t.Fatalf("offline made %d forge calls", n)
	}
	if _, err := os.Stat(filepath.Join(h.srv.DataDir, "backups")); err == nil {
		t.Fatalf("offline wrote a backup")
	}
}

func TestStatusListsForgeAliases(t *testing.T) {
	t.Parallel()
	f := newDebugFixture(t)
	var acc int64
	f.h.srv.DB.QueryRow(`SELECT id FROM forge_accounts`).Scan(&acc)
	if _, err := f.h.srv.DB.Exec(`INSERT INTO forge_host_aliases (account_id, host, source) VALUES (?, 'nas.tail', 'user')`, acc); err != nil {
		t.Fatal(err)
	}
	_, b := f.do(t, "GET", "/api/v1/status", f.token)
	var st struct {
		Forges []struct {
			ID      int64
			Aliases []struct{ Host, Source string } `json:"host_aliases"`
		}
	}
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Forges) != 1 || len(st.Forges[0].Aliases) != 1 || st.Forges[0].Aliases[0].Host != "nas.tail" {
		t.Fatalf("forges in status: %+v", st.Forges)
	}
	// The forges page (which lists aliases and suggestions) still reads fine
	// with a token and changes nothing.
	before := dbChecksum(t, f.h.srv.DB)
	if resp, body := f.do(t, "GET", "/forges", f.token); resp.StatusCode != 200 || !bytes.Contains(body, []byte("nas.tail")) {
		t.Fatalf("forges page: %d", resp.StatusCode)
	}
	if dbChecksum(t, f.h.srv.DB) != before {
		t.Fatalf("forges page wrote")
	}
}
