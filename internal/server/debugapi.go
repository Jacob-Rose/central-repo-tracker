package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

// The read-only debug API: GET /api/v1/*, behind requireRead. Nothing here
// writes to the database. See docs/debug-access.md.

// exportDeny: tables never exported or included in the sanitized copy.
var exportDeny = map[string]bool{"sessions": true, "enroll_codes": true, "api_tokens": true, "user_tokens": true, "user_settings": true,
	"user_totp": true, "user_recovery_codes": true, "login_steps": true}

const debugWindow = 30 * 24 * time.Hour

// --- status ---

func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := map[string]any{
		"version":    version.Version,
		"commit":     version.Commit,
		"user":       viewer(ctx).Username,
		"started_at": s.StartedAt.Unix(),
		"uptime_s":   int64(time.Since(s.StartedAt).Seconds()),
		"go_version": runtime.Version(),
		"offline":    s.Offline,
	}
	// A member's token sees their own forges and devices, not the server's
	// internals.
	if viewer(ctx).Can(PermServer) {
		out["hub"] = map[string]int{"ui_streams": s.Hub.UICount()}
		out["jobs"] = s.jobs.list()
		if err := s.statusInternals(ctx, out); err != nil {
			s.apiFail(w, err)
			return
		}
	}

	accs, err := s.forgeAccounts(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	aliases, err := s.forgeAliases(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	forges := []map[string]any{}
	for _, a := range accs {
		al := []map[string]string{}
		for _, x := range aliases[a.ID] {
			al = append(al, map[string]string{"host": x.Host, "source": x.Source})
		}
		forges = append(forges, map[string]any{"id": a.ID, "kind": a.Kind, "host": a.Host, "base_url": a.BaseURL,
			"username": a.Username, "last_sync": a.LastSync, "last_error": a.LastError, "repos": a.Repos,
			"host_aliases": al})
	}
	out["forges"] = forges

	devs := []map[string]any{}
	own, args := scope(ctx, ownDevice)
	if rows, err := s.DB.QueryContext(ctx, `SELECT d.id, d.name, d.os, d.arch, d.agent_version, d.last_seen, d.skew_s, d.queue_depth,
		d.revoked_at IS NOT NULL FROM devices d WHERE 1=1`+own+` ORDER BY d.name`, args...); err == nil {
		for rows.Next() {
			var id, name, os, arch, ver string
			var seen, skew, q int64
			var revoked bool
			_ = rows.Scan(&id, &name, &os, &arch, &ver, &seen, &skew, &q, &revoked)
			devs = append(devs, map[string]any{"id": id, "name": name, "os": os, "arch": arch, "agent_version": ver,
				"last_seen": seen, "skew_s": skew, "queue_depth": q, "revoked": revoked})
		}
		rows.Close()
	}
	out["devices"] = devs
	writeJSON(w, http.StatusOK, out)
}

// statusInternals adds the database and settings to the status.
func (s *Server) statusInternals(ctx context.Context, out map[string]any) error {
	db := map[string]any{}
	var pages, pageSize int64
	_ = s.DB.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages)
	_ = s.DB.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize)
	db["size_bytes"] = pages * pageSize
	if s.DataDir != "" {
		if fi, err := os.Stat(filepath.Join(s.DataDir, "rtd.db")); err == nil {
			db["file_bytes"] = fi.Size()
		}
		if fi, err := os.Stat(filepath.Join(s.DataDir, "rtd.db-wal")); err == nil {
			db["wal_bytes"] = fi.Size()
		}
	}
	var migs []map[string]any
	if rows, err := s.DB.QueryContext(ctx, `SELECT name, applied_at FROM schema_migrations ORDER BY name`); err == nil {
		for rows.Next() {
			var n string
			var at int64
			_ = rows.Scan(&n, &at)
			migs = append(migs, map[string]any{"name": n, "applied_at": at})
		}
		rows.Close()
	}
	db["migrations"] = migs
	tables, err := s.tables(ctx)
	if err != nil {
		return err
	}
	counts := map[string]int64{}
	for _, t := range tables {
		var n int64
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(t)).Scan(&n)
		counts[t] = n
	}
	db["row_counts"] = counts
	out["db"] = db

	env := map[string]bool{}
	for _, k := range s.EnvSettings {
		env[k] = true
	}
	settings := map[string]any{}
	for k, def := range settingDefaults {
		v, src := def, "default"
		if dv := getSetting(ctx, s.DB, k); dv != "" {
			v, src = dv, "db"
		}
		if env[k] {
			src = "env"
		}
		if secretSettings[k] {
			v = map[bool]string{true: "set", false: ""}[v != ""]
		}
		settings[k] = map[string]string{"value": v, "source": src}
	}
	out["settings"] = settings
	return nil
}

// --- export ---

func (s *Server) tables(ctx context.Context) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Server) columns(ctx context.Context, table string) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		cols[n] = true
	}
	return cols, rows.Err()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// exportQuery builds the SELECT for one table: every table not in
// exportDeny, so tables added later show up without code changes. repo != 0
// keeps only that repo's rows where the table links to a repo.
func (s *Server) exportQuery(ctx context.Context, table string, repo int64) (string, []any, error) {
	cols, err := s.columns(ctx, table)
	if err != nil {
		return "", nil, err
	}
	cutoff := time.Now().Add(-debugWindow).Unix()
	var where []string
	var args []any
	switch table {
	case "checkout_events":
		where, args = append(where, "at >= ?"), append(args, cutoff)
	case "attention_items":
		where, args = append(where, "(resolved_at IS NULL OR resolved_at >= ?)"), append(args, cutoff)
	}
	if repo != 0 {
		switch {
		case table == "repos":
			where, args = append(where, "id = ?"), append(args, repo)
		case table == "repo_merges":
			where, args = append(where, "(target = ? OR merged = ?)"), append(args, repo, repo)
		case cols["repo_id"]:
			where, args = append(where, "repo_id = ?"), append(args, repo)
		case cols["checkout_id"]:
			where, args = append(where, "checkout_id IN (SELECT id FROM checkouts WHERE repo_id = ?)"), append(args, repo)
		case cols["forge_repo_id"]:
			where, args = append(where, "forge_repo_id IN (SELECT id FROM forge_repos WHERE repo_id = ?)"), append(args, repo)
		case cols["device_id"] && cols["checkout_key"]:
			where, args = append(where, "(device_id, checkout_key) IN (SELECT device_id, key FROM checkouts WHERE repo_id = ?)"), append(args, repo)
		}
	}
	w := ""
	if len(where) > 0 {
		w = " WHERE " + strings.Join(where, " AND ")
	}
	if table == "checkout_history" {
		// Counts only: the fingerprints themselves aren't useful to read.
		return `SELECT checkout_id, level, COUNT(*) AS samples FROM checkout_history` + w + ` GROUP BY checkout_id, level`, args, nil
	}
	q := `SELECT * FROM ` + quoteIdent(table) + w
	if cols["id"] {
		q += ` ORDER BY id`
	}
	return q, args, nil
}

// jsonColumns are TEXT columns holding JSON, exported parsed.
var jsonColumns = map[string]bool{"checkouts.state": true, "repo_refs.branches": true, "repo_refs.remotes": true}

// sanitizeRow masks secrets in place: device token hashes, forge tokens and
// secret settings. It returns false to drop the row.
func sanitizeRow(table string, row map[string]any) bool {
	switch table {
	case "devices":
		if _, ok := row["token_hash"]; ok {
			row["token_hash"] = "[masked]"
		}
	case "forge_accounts":
		delete(row, "token_enc")
	case "users":
		delete(row, "password_hash")
	case "settings":
		if k, _ := row["k"].(string); secretSettings[k] {
			v, _ := row["v"].(string)
			row["v"] = map[bool]string{true: "set", false: ""}[v != ""]
		}
	}
	return !exportDeny[table]
}

func (s *Server) exportTable(ctx context.Context, table string, repo int64) ([]map[string]any, error) {
	q, args, err := s.exportQuery(ctx, table, repo)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(names))
		for i, n := range names {
			v := vals[i]
			if str, ok := v.(string); ok && jsonColumns[table+"."+n] && json.Valid([]byte(str)) {
				v = json.RawMessage(str)
			}
			row[n] = v
		}
		if sanitizeRow(table, row) {
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

func (s *Server) apiExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var repo int64
	if v := r.URL.Query().Get("repo"); v != "" {
		var err error
		if repo, err = strconv.ParseInt(v, 10, 64); err != nil {
			httpError(w, http.StatusBadRequest, "repo must be a number")
			return
		}
	}
	tables, err := s.tables(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	data := map[string]any{}
	for _, t := range tables {
		if exportDeny[t] {
			continue
		}
		rows, err := s.exportTable(ctx, t, repo)
		if err != nil {
			s.apiFail(w, fmt.Errorf("%s: %w", t, err))
			return
		}
		data[t] = rows
	}
	out := map[string]any{"generated_at": time.Now().Unix(), "version": version.Version, "tables": data}
	if repo != 0 {
		out["repo"] = repo
	}
	writeJSON(w, http.StatusOK, out)
}

// --- explain ---

func (s *Server) apiExplain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil { // a slug
		if id, _, err = s.resolveRepoRef(ctx, r.PathValue("id")); err != nil {
			s.apiFail(w, err)
			return
		}
	}
	if id != 0 && !s.repoVisible(ctx, id) {
		httpError(w, http.StatusNotFound, "no such repo")
		return
	}
	var name, title, slug string
	var created int64
	err = s.DB.QueryRowContext(ctx, `SELECT name, title, slug, created_at FROM repos WHERE id = ?`, id).Scan(&name, &title, &slug, &created)
	if err == sql.ErrNoRows {
		// It may have been merged into another repo.
		var target int64
		if s.DB.QueryRowContext(ctx, `SELECT target FROM repo_merges WHERE merged = ? ORDER BY at DESC LIMIT 1`, id).Scan(&target) == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "repo was merged", "merged_into": target})
			return
		}
		httpError(w, http.StatusNotFound, "no such repo")
		return
	}
	if err != nil {
		s.apiFail(w, err)
		return
	}
	out := map[string]any{"repo": map[string]any{"id": id, "name": name, "title": title, "slug": slug, "created_at": created}}

	q := func(key, query string, args ...any) bool {
		rows, err := s.queryMaps(ctx, query, args...)
		if err != nil {
			s.apiFail(w, fmt.Errorf("%s: %w", key, err))
			return false
		}
		out[key] = rows
		return true
	}
	forge, forgeArgs := scope(ctx, ownForge)
	att, attArgs := scope(ctx, ownAttention)
	// Identities and merges hold everyone's remote URLs: admins only.
	if viewer(ctx).Can(PermEveryone) && (!q("identities", `SELECT kind, value FROM repo_identities WHERE repo_id = ? ORDER BY kind, value`, id) ||
		!q("merges", `SELECT at, merged, name, reason, detail FROM repo_merges WHERE target = ? ORDER BY at`, id)) {
		return
	}
	if !q("forge_repos", `SELECT fr.id, a.host, a.kind, fr.full_name, fr.norm_url, fr.html_url, fr.default_branch, fr.mirror,
			fr.fork, fr.archived, fr.pushed_at FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id
			WHERE fr.repo_id = ?`+forge+` ORDER BY a.host, fr.full_name`, append([]any{id}, forgeArgs...)...) ||
		!q("attention", `SELECT a.id, a.rule, a.subject, a.severity, a.title, a.detail, a.first_seen, a.last_seen, a.dismissed
			FROM attention_items a WHERE a.repo_id = ? AND a.resolved_at IS NULL`+att+` ORDER BY a.first_seen`, append([]any{id}, attArgs...)...) {
		return
	}

	// Checkouts per device with each one's remotes as reported, and which
	// repo owns each URL identity (normally this one; a URL split off by the
	// user, or not yet recorded, shows otherwise).
	own, ownArgs := scope(ctx, ownDevice)
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.device_id, d.name, d.revoked_at IS NOT NULL, c.key, c.kind, c.parent_key,
			c.display_path, c.branch, c.status, c.observed_at, c.state, COALESCE(r.remotes, '[]')
		FROM checkouts c JOIN devices d ON d.id = c.device_id
		LEFT JOIN repo_refs r ON r.device_id = c.device_id AND r.checkout_key = c.key
		WHERE c.repo_id = ?`+own+` ORDER BY d.name, c.display_path`, append([]any{id}, ownArgs...)...)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	type remote struct {
		Name     string `json:"name"`
		URL      string `json:"url"`           // normalized host/owner/name, as the agent reported it
		Key      string `json:"canonical_key"` // after host aliases and case folding
		Forge    string `json:"forge,omitempty"`
		Identity *int64 `json:"identity_repo"`
	}
	type co struct {
		ID          int64           `json:"id"`
		DeviceID    string          `json:"device_id"`
		DeviceName  string          `json:"device_name"`
		DeviceGone  bool            `json:"device_revoked"`
		Key         string          `json:"key"`
		Kind        string          `json:"kind"`
		ParentKey   string          `json:"parent_key,omitempty"`
		Path        string          `json:"path"`
		Branch      string          `json:"branch"`
		Status      string          `json:"status"`
		ObservedAt  int64           `json:"observed_at"`
		Remotes     []remote        `json:"remotes"`
		RootCommits []string        `json:"root_commits"`
		HasHistory  bool            `json:"has_history"`
		RefRemotes  json.RawMessage `json:"ref_remotes"`
	}
	var cos []co
	for rows.Next() {
		var c co
		var state, refRemotes string
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.DeviceName, &c.DeviceGone, &c.Key, &c.Kind, &c.ParentKey, &c.Path,
			&c.Branch, &c.Status, &c.ObservedAt, &state, &refRemotes); err != nil {
			rows.Close()
			s.apiFail(w, err)
			return
		}
		var snap struct {
			RepoHints struct {
				RootCommits []string `json:"root_commits"`
				Remotes     []struct{ Name, URL string }
				History     json.RawMessage `json:"history"`
			} `json:"repo_hints"`
		}
		_ = json.Unmarshal([]byte(state), &snap)
		c.RootCommits = snap.RepoHints.RootCommits
		c.HasHistory = len(snap.RepoHints.History) > 0 && string(snap.RepoHints.History) != "null"
		for _, rm := range snap.RepoHints.Remotes {
			c.Remotes = append(c.Remotes, remote{Name: rm.Name, URL: rm.URL})
		}
		if json.Valid([]byte(refRemotes)) {
			c.RefRemotes = json.RawMessage(refRemotes)
		}
		cos = append(cos, c)
	}
	rows.Close()
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	for i := range cos {
		for j := range cos[i].Remotes {
			key, fr := ix.Resolve(cos[i].Remotes[j].URL)
			cos[i].Remotes[j].Key = key
			if fr != nil {
				cos[i].Remotes[j].Forge = fr.Label()
			}
			var owner int64
			if cos[i].Remotes[j].URL != "" && s.DB.QueryRowContext(ctx, `SELECT repo_id FROM repo_identities
				WHERE kind = 'remote_url' AND value = ?`, cos[i].Remotes[j].URL).Scan(&owner) == nil {
				cos[i].Remotes[j].Identity = &owner
			}
		}
	}
	out["checkouts"] = cos
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) queryMaps(ctx context.Context, q string, args ...any) ([]map[string]any, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, _ := rows.Columns()
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, n := range names {
			m[n] = vals[i]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- logs ---

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since := time.Time{}
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			httpError(w, http.StatusBadRequest, "since must be unix seconds")
			return
		}
		since = time.Unix(n, 0)
	}
	minLevel := slog.LevelDebug
	if v := q.Get("level"); v != "" {
		if err := minLevel.UnmarshalText([]byte(v)); err != nil {
			httpError(w, http.StatusBadRequest, "level must be debug, info, warn or error")
			return
		}
	}
	limit := 500
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			httpError(w, http.StatusBadRequest, "limit must be a positive number")
			return
		}
		limit = min(n, LogRingSize)
	}
	recs := []LogRecord{}
	if s.Logs != nil {
		recs = s.Logs.Records(since, minLevel, limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": recs, "ring": s.Logs != nil})
}

// --- sanitized database copy ---

// apiExportDB streams a consistent copy of the database with every secret
// removed: no sessions, enroll codes or API tokens, no device token hashes,
// no forge tokens and no secret settings. The copy is VACUUMed after
// scrubbing so deleted rows are gone from the file.
func (s *Server) apiExportDB(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path, cleanup, err := s.sanitizedCopy(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	defer cleanup()
	f, err := os.Open(path)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", `attachment; filename="rtd-sanitized-`+time.Now().Format("2006-01-02")+`.db"`)
	if fi != nil {
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) sanitizedCopy(ctx context.Context) (string, func(), error) {
	// Next to the database when there is a data dir: same disk, not tmpfs.
	dir, err := os.MkdirTemp(s.DataDir, "export-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "rtd.db")
	if _, err := s.DB.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		cleanup()
		return "", nil, err
	}
	cp, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	cp.SetMaxOpenConns(1)
	defer cp.Close()
	var tables []string
	if rows, err := cp.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`); err == nil {
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			tables = append(tables, n)
		}
		rows.Close()
	}
	var stmts []string
	for t := range exportDeny {
		if slices.Contains(tables, t) {
			stmts = append(stmts, `DELETE FROM `+quoteIdent(t))
		}
	}
	stmts = append(stmts,
		`UPDATE devices SET token_hash = 'scrubbed-' || id`,
		`UPDATE forge_accounts SET token_enc = X''`,
		`UPDATE users SET password_hash = ''`,
		`UPDATE settings SET v = '' WHERE k IN ('webhook_secret', 'ci_token', 'ntfy_url')`,
		`VACUUM`,
	)
	for _, q := range stmts {
		if _, err := cp.ExecContext(ctx, q); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("scrub: %s: %w", q, err)
		}
	}
	if err := cp.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

func (s *Server) apiFail(w http.ResponseWriter, err error) {
	s.Log.Error("api", "err", err)
	httpError(w, http.StatusInternalServerError, "internal error")
}
