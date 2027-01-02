package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

// --- encryption of stored secrets (AES-256-GCM) ---

func (s *Server) aead() (cipher.AEAD, error) {
	k := sha256.Sum256(s.SecretKey)
	b, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// What a sealed value is for; it can't be opened as anything else.
const (
	sealForge = "forge-token"
	sealTOTP  = "totp-secret"
)

func (s *Server) seal(plain string) ([]byte, error) { return s.sealFor(sealForge, plain) }

func (s *Server) open(enc []byte) (string, error) { return s.openFor(sealForge, enc) }

func (s *Server) sealFor(use, plain string) ([]byte, error) {
	g, err := s.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	_, _ = rand.Read(nonce)
	return g.Seal(nonce, nonce, []byte(plain), []byte(use)), nil
}

func (s *Server) openFor(use string, enc []byte) (string, error) {
	g, err := s.aead()
	if err != nil {
		return "", err
	}
	if len(enc) < g.NonceSize() {
		return "", errors.New("bad ciphertext")
	}
	p, err := g.Open(nil, enc[:g.NonceSize()], enc[g.NonceSize():], []byte(use))
	if err != nil {
		return "", errors.New("cannot decrypt the " + use + " (was RT_SECRET_KEY / secret.key changed?)")
	}
	return string(p), nil
}

// --- accounts ---

type ForgeAccount struct {
	ID        int64
	Kind      string
	BaseURL   string
	Host      string
	Username  string
	LastSync  int64
	LastError string
	Repos     int
	Aliases   []ForgeAlias
	Owners    []ForgeOwner // other owners the forge lists repos for
	UserID    int64        // 0 = org-wide
	Owner     string       // its user's name ("" = org-wide)
}

// ForgeOwner is an org (or another user) whose repos an account can see.
type ForgeOwner struct {
	Name    string
	Include bool
	Repos   int
}

func (s *Server) forgeAccounts(ctx context.Context) ([]ForgeAccount, error) {
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id, a.kind, a.base_url, a.host, a.username, a.last_sync, a.last_error,
		(SELECT COUNT(*) FROM forge_repos r WHERE r.account_id = a.id), COALESCE(a.user_id, 0), COALESCE(u.username, '')
		FROM forge_accounts a LEFT JOIN users u ON u.id = a.user_id WHERE 1=1`+own+` ORDER BY a.host`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ForgeAccount
	for rows.Next() {
		var a ForgeAccount
		if err := rows.Scan(&a.ID, &a.Kind, &a.BaseURL, &a.Host, &a.Username, &a.LastSync, &a.LastError, &a.Repos, &a.UserID, &a.Owner); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Server) forgeClient(ctx context.Context, id int64) (forge.Forge, *ForgeAccount, error) {
	var a ForgeAccount
	var enc []byte
	err := s.DB.QueryRowContext(ctx, `SELECT id, kind, base_url, host, username, token_enc FROM forge_accounts WHERE id = ?`, id).
		Scan(&a.ID, &a.Kind, &a.BaseURL, &a.Host, &a.Username, &enc)
	if err != nil {
		return nil, nil, err
	}
	tok, err := s.open(enc)
	if err != nil {
		return nil, &a, err
	}
	f, err := forge.New(a.Kind, a.BaseURL, tok)
	return f, &a, err
}

func (s *Server) forgesPage(w http.ResponseWriter, r *http.Request) {
	accs, err := s.forgeAccounts(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	aliases, err := s.forgeAliases(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	owners, err := s.forgeOwners(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	for i := range accs {
		accs[i].Aliases = aliases[accs[i].ID]
		accs[i].Owners = owners[accs[i].ID]
	}
	// Aliases change how everyone's remotes are matched: admins only.
	var sugg []AliasSuggestion
	if viewer(r.Context()).Can(PermForges) {
		if sugg, err = s.aliasSuggestions(r.Context()); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.render(w, r, "forges", "Forges", map[string]any{"Accounts": accs, "Suggestions": sugg, "Error": r.URL.Query().Get("error")})
}

// ownsForge checks that the viewer may change the forge account in the path:
// their own, or any for an admin. Otherwise it answers 404.
func (s *Server) ownsForge(w http.ResponseWriter, r *http.Request) bool {
	own, args := scope(r.Context(), `a.user_id = ?`)
	var n int
	_ = s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM forge_accounts a WHERE a.id = ?`+own,
		append([]any{r.PathValue("id")}, args...)...).Scan(&n)
	if n == 0 {
		http.NotFound(w, r)
	}
	return n > 0
}

func (s *Server) addForge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	kind := r.FormValue("kind")
	base := strings.TrimSuffix(strings.TrimSpace(r.FormValue("base_url")), "/")
	token := strings.TrimSpace(r.FormValue("token"))
	switch {
	case kind == "github" && base == "":
		base = "https://github.com"
	case kind == "gitlab" && base == "":
		base = "https://gitlab.com"
	}
	u, err := url.Parse(base)
	// A plain git remote may be public (no token); API forges need one.
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (token == "" && kind != "git") {
		http.Redirect(w, r, "/forges?error="+url.QueryEscape("Enter a valid URL and token."), http.StatusSeeOther)
		return
	}
	if s.Offline {
		http.Redirect(w, r, "/forges?error="+url.QueryEscape("Offline mode: forges can't be added."), http.StatusSeeOther)
		return
	}
	f, err := forge.New(kind, base, token)
	if err != nil {
		http.Redirect(w, r, "/forges?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	user, err := f.Whoami(cctx)
	if err != nil {
		http.Redirect(w, r, "/forges?error="+url.QueryEscape("Token check failed: "+err.Error()), http.StatusSeeOther)
		return
	}
	enc, err := s.seal(token)
	if err != nil {
		s.fail(w, err)
		return
	}
	host := strings.ToLower(u.Hostname())
	owner := any(viewer(ctx).ID)
	if viewer(ctx).Can(PermForges) && r.FormValue("org") == "1" {
		owner = nil // org-wide: every user sees its repos
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at, user_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		kind, base, host, user, enc, time.Now().Unix(), owner)
	if err != nil {
		s.fail(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.startSync(ctx, id)
	http.Redirect(w, r, "/forges?flash="+url.QueryEscape("Connected as "+user+" on "+host+". Syncing…"), http.StatusSeeOther)
}

func (s *Server) forgeOwners(ctx context.Context) (map[int64][]ForgeOwner, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT account_id, owner, include, repos FROM forge_account_owners
		WHERE repos > 0 OR include = 1 ORDER BY include DESC, repos DESC, owner`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]ForgeOwner{}
	for rows.Next() {
		var id int64
		var o ForgeOwner
		if err := rows.Scan(&id, &o.Name, &o.Include, &o.Repos); err != nil {
			return nil, err
		}
		out[id] = append(out[id], o)
	}
	return out, rows.Err()
}

// setForgeOwners saves which other owners' repos an account tracks, then
// syncs so the change shows.
func (s *Server) setForgeOwners(w http.ResponseWriter, r *http.Request) {
	if !s.ownsForge(w, r) {
		return
	}
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := r.ParseForm(); err != nil {
		s.fail(w, err)
		return
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE forge_account_owners SET include = 0 WHERE account_id = ?`, id); err != nil {
		s.fail(w, err)
		return
	}
	for _, o := range r.PostForm["owner"] {
		if _, err := tx.ExecContext(ctx, `UPDATE forge_account_owners SET include = 1 WHERE account_id = ? AND owner = ?`,
			id, strings.ToLower(o)); err != nil {
			s.fail(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		s.fail(w, err)
		return
	}
	s.startSync(ctx, id)
	http.Redirect(w, r, "/forges?flash=Saved.+Syncing…", http.StatusSeeOther)
}

func (s *Server) deleteForge(w http.ResponseWriter, r *http.Request) {
	if !s.ownsForge(w, r) {
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM forge_accounts WHERE id = ?`, r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/forges?flash=Removed", http.StatusSeeOther)
}

func (s *Server) syncForgeNow(w http.ResponseWriter, r *http.Request) {
	if !s.ownsForge(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.startSync(r.Context(), id)
	http.Redirect(w, r, "/forges?flash=Sync+started", http.StatusSeeOther)
}

// --- sync ---

// startSync syncs an account in the background. One interrupted by a
// shutdown doesn't count as done: the next poll does it again.
func (s *Server) startSync(ctx context.Context, id int64) {
	s.life.run(ctx, "forge sync "+itoa(id), 0, func(ctx context.Context) { s.syncAccountLogged(ctx, id) })
}

func (s *Server) syncAccountLogged(ctx context.Context, id int64) {
	if s.Offline {
		return
	}
	ctx = asSystem(ctx) // a sync joins and compares everyone's copies
	s.forgeMu.Lock()
	defer s.forgeMu.Unlock()
	if ctx.Err() != nil {
		return // stopped while waiting for its turn
	}
	done := s.jobs.start("forge_poll:" + itoa(id))
	err := s.syncAccount(ctx, id)
	if ctx.Err() != nil {
		done(ctx.Err(), time.Time{})
		return // last_sync stays, so it is still due
	}
	done(err, time.Now().Add(time.Duration(s.settingInt(ctx, "forge_poll_minutes"))*time.Minute))
	msg := ""
	if err != nil {
		msg = err.Error()
		s.Log.Warn("forge sync", "account", id, "err", err)
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE forge_accounts SET last_sync = ?, last_error = ? WHERE id = ?`, time.Now().Unix(), msg, id)
	s.runCompares(ctx)
	s.Changed()
}

// syncAccount refreshes the repo list, then branches of repos pushed since
// the last fetch. A steady-state poll is one or two list calls.
func (s *Server) syncAccount(ctx context.Context, id int64) error {
	f, acc, err := s.forgeClient(ctx, id)
	if err != nil {
		return err
	}
	repos, err := f.ListRepos(ctx)
	if err != nil {
		return err
	}
	type need struct {
		id       int64
		fullName string
		pushedAt int64
	}
	var refresh, pulls, issues, merges []need

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	included, err := includedOwners(ctx, tx, acc)
	if err != nil {
		return err
	}
	owners := map[string]int{}
	keep := map[string]bool{}
	hosts := map[string]bool{}
	for _, r := range repos {
		norm := gitx.NormalizeRemote(r.HTMLURL, nil)
		if norm == "" {
			continue
		}
		// The hosts the forge itself puts in its URLs are names for it.
		for _, u := range []string{r.HTMLURL, r.CloneURL, r.SSHURL} {
			if h := hostOfURL(u); h != "" {
				hosts[h] = true
			}
		}
		urls := []string{norm}
		// Skip ssh://localhost-style URLs: Gitea without SSH_DOMAIN reports them.
		if ssh := gitx.NormalizeRemote(r.SSHURL, nil); ssh != "" && ssh != norm && hostOfURL(r.SSHURL) != "" {
			urls = append(urls, ssh)
		}
		// A pull mirror is the same project as what it mirrors.
		if orig := gitx.NormalizeRemote(r.OriginalURL, nil); orig != "" && orig != norm {
			urls = append(urls, orig)
		}
		// Other owners' repos (orgs the user merely belongs to) only when
		// opted in, or when some device has the repo checked out.
		if acc.Kind != "git" {
			owner := repoOwner(r.FullName)
			if owner != strings.ToLower(acc.Username) {
				owners[owner]++
				if !included[owner] && !checkedOut(ctx, tx, urls) {
					continue
				}
			}
		}
		keep[r.FullName] = true
		mirrorOf := gitx.NormalizeRemote(r.OriginalURL, nil)
		repoID, err := s.repoForURLs(ctx, tx, urls, nameFromFull(r.FullName), mirrorOf)
		if err != nil {
			return err
		}
		var frID, branchesAt, mergesAt int64
		err = tx.QueryRowContext(ctx, `INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch,
				description, private, archived, fork, mirror, mirror_interval, pushed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, full_name) DO UPDATE SET repo_id = excluded.repo_id, norm_url = excluded.norm_url,
				html_url = excluded.html_url, default_branch = excluded.default_branch, description = excluded.description,
				private = excluded.private, archived = excluded.archived, fork = excluded.fork, mirror = excluded.mirror,
				mirror_interval = excluded.mirror_interval, pushed_at = excluded.pushed_at
			RETURNING id, branches_at, merges_at`,
			acc.ID, repoID, r.FullName, norm, r.HTMLURL, r.DefaultBranch, r.Description,
			boolInt(r.Private), boolInt(r.Archived), boolInt(r.Fork), boolInt(r.Mirror), int64(r.MirrorInterval.Seconds()),
			r.PushedAt).Scan(&frID, &branchesAt, &mergesAt)
		if err != nil {
			return err
		}
		if branchesAt == 0 || branchesAt != r.PushedAt {
			refresh = append(refresh, need{frID, r.FullName, r.PushedAt})
		}
		if mergesAt != r.PushedAt { // merging pushes
			merges = append(merges, need{frID, r.FullName, r.PushedAt})
		}
		if !r.Archived && (r.OpenPulls != 0 || hasPulls(ctx, tx, frID)) {
			pulls = append(pulls, need{id: frID, fullName: r.FullName})
		}
		if !r.Archived && (r.OpenIssues != 0 || hasIssues(ctx, tx, frID)) {
			issues = append(issues, need{id: frID, fullName: r.FullName})
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM forge_host_aliases WHERE account_id = ? AND source = 'api'`, acc.ID); err != nil {
		return err
	}
	for h := range hosts {
		if h == acc.Host {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO forge_host_aliases (account_id, host, source) VALUES (?, ?, 'api')`,
			acc.ID, h); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forge_account_owners SET repos = 0 WHERE account_id = ?`, acc.ID); err != nil {
		return err
	}
	for o, n := range owners {
		if _, err := tx.ExecContext(ctx, `INSERT INTO forge_account_owners (account_id, owner, repos) VALUES (?, ?, ?)
			ON CONFLICT(account_id, owner) DO UPDATE SET repos = excluded.repos`, acc.ID, o, n); err != nil {
			return err
		}
	}
	// Forget repos that are gone from the account (or no longer tracked).
	rows, err := tx.QueryContext(ctx, `SELECT id, full_name FROM forge_repos WHERE account_id = ?`, acc.ID)
	if err != nil {
		return err
	}
	var drop []int64
	for rows.Next() {
		var fid int64
		var fn string
		_ = rows.Scan(&fid, &fn)
		if !keep[fn] {
			drop = append(drop, fid)
		}
	}
	rows.Close()
	for _, fid := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM forge_repos WHERE id = ?`, fid); err != nil {
			return err
		}
	}
	if len(drop) > 0 {
		// Repos that only existed because a forge listed them.
		if err := dropEmptyRepos(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	var firstErr error
	for _, n := range refresh {
		if err := s.refreshBranches(ctx, f, n.id, n.fullName, n.pushedAt); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", n.fullName, err)
		}
	}
	for _, n := range pulls {
		if err := s.refreshPulls(ctx, f, n.id, n.fullName); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: pull requests: %w", n.fullName, err)
		}
	}
	for _, n := range issues {
		if err := s.refreshIssues(ctx, f, n.id, n.fullName); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: issues: %w", n.fullName, err)
		}
	}
	for _, n := range merges {
		if err := s.refreshMerges(ctx, f, n.id, n.fullName, n.pushedAt); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: merged pull requests: %w", n.fullName, err)
		}
	}
	return firstErr
}

// dropEmptyRepos deletes repos no device and no forge has any more.
func dropEmptyRepos(ctx context.Context, q execQuerier) error {
	_, err := q.ExecContext(ctx, `DELETE FROM repos WHERE
		NOT EXISTS (SELECT 1 FROM checkouts c WHERE c.repo_id = repos.id) AND
		NOT EXISTS (SELECT 1 FROM forge_repos f WHERE f.repo_id = repos.id)`)
	return err
}

func (s *Server) refreshBranches(ctx context.Context, f forge.Forge, frID int64, fullName string, pushedAt int64) error {
	bs, err := f.ListBranches(ctx, fullName)
	if err != nil && !errors.Is(err, forge.ErrNotFound) {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM forge_branches WHERE forge_repo_id = ?`, frID); err != nil {
		return err
	}
	for _, b := range bs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, ?, ?)`, frID, b.Name, b.OID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forge_repos SET branches_at = ? WHERE id = ?`, max(pushedAt, 1), frID); err != nil {
		return err
	}
	return tx.Commit()
}

// repoForURLs finds or creates the canonical repo for forge URLs, merging
// repos that turn out to be the same, and records the identities. mirrorOf
// is the URL a pull mirror copies ("" if none), for the merge log.
func (s *Server) repoForURLs(ctx context.Context, tx *sql.Tx, urls []string, name, mirrorOf string) (int64, error) {
	ids, err := identityCands(ctx, tx, "remote_url", urls, "remote_url")
	if err != nil {
		return 0, err
	}
	for i := range ids {
		if mirrorOf != "" && ids[i].detail == mirrorOf {
			ids[i].reason = "forge_mirror"
		}
	}
	var target int64
	if len(ids) == 0 {
		if target, err = createRepo(ctx, tx, name); err != nil {
			return 0, err
		}
	} else {
		target = ids[0].id
		if _, err := safeMerge(ctx, tx, target, ids[1:]); err != nil {
			return 0, err
		}
	}
	for _, u := range urls {
		var owner int64
		if tx.QueryRowContext(ctx, `SELECT repo_id FROM repo_identities WHERE kind = 'remote_url' AND value = ?`, u).Scan(&owner) == nil &&
			owner != target {
			continue // split off by the user
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_identities (kind, value, repo_id) VALUES ('remote_url', ?, ?)
			ON CONFLICT(kind, value) DO UPDATE SET repo_id = excluded.repo_id`, u, target); err != nil {
			return 0, err
		}
	}
	return target, nil
}

// repoOwner is the owner part of a full name, lowercase: "epicgames" for
// "EpicGames/UGCExample", "group/sub" for a nested GitLab project.
func repoOwner(full string) string {
	if i := strings.LastIndex(full, "/"); i >= 0 {
		return strings.ToLower(full[:i])
	}
	return ""
}

// includedOwners are the owners the user opted in for an account.
func includedOwners(ctx context.Context, tx *sql.Tx, acc *ForgeAccount) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT owner FROM forge_account_owners WHERE account_id = ? AND include = 1`, acc.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]bool{}
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			return nil, err
		}
		m[o] = true
	}
	return m, rows.Err()
}

// checkedOut reports whether a device has a checkout of the repo behind any
// of these URLs (devices record GitHub paths case-folded too).
func checkedOut(ctx context.Context, tx *sql.Tx, urls []string) bool {
	for _, u := range urls {
		var one int
		if tx.QueryRowContext(ctx, `SELECT 1 FROM repo_identities i JOIN checkouts c ON c.repo_id = i.repo_id
			WHERE i.kind = 'remote_url' AND i.value IN (?, ?) LIMIT 1`, u, strings.ToLower(u)).Scan(&one) == nil {
			return true
		}
	}
	return false
}

func nameFromFull(full string) string {
	if i := strings.LastIndex(full, "/"); i >= 0 {
		return full[i+1:]
	}
	return full
}

// pollForges syncs every account whose poll interval has passed.
func (s *Server) pollForges(ctx context.Context) {
	if s.Offline {
		return
	}
	every := int64(s.settingInt(ctx, "forge_poll_minutes")) * 60
	accs, err := s.forgeAccounts(ctx)
	if err != nil {
		return
	}
	for _, a := range accs {
		if ctx.Err() != nil {
			return
		}
		if time.Now().Unix()-a.LastSync >= every {
			s.syncAccountLogged(ctx, a.ID)
		}
	}
}

func (s *Server) attachForgeRepos(ctx context.Context, repos map[int64]*Repo) error {
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT fr.repo_id, a.host, fr.full_name, fr.html_url, fr.default_branch,
		fr.private, fr.archived, fr.fork, fr.mirror, fr.pushed_at, a.user_id IS NOT NULL
		FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id WHERE fr.repo_id IS NOT NULL`+own+` ORDER BY a.host, a.user_id IS NULL`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var f ForgeRepo
		var priv, arch, fork, mirror int
		if err := rows.Scan(&id, &f.Host, &f.FullName, &f.URL, &f.DefaultBranch, &priv, &arch, &fork, &mirror, &f.PushedAt, &f.own); err != nil {
			return err
		}
		f.Private, f.Archived, f.Fork, f.Mirror = priv == 1, arch == 1, fork == 1, mirror == 1
		// Two people's accounts can list the same repo; show it once.
		if r := repos[id]; r != nil && !slices.ContainsFunc(r.Forge, func(o ForgeRepo) bool { return o.Host == f.Host && o.FullName == f.FullName }) {
			r.Forge = append(r.Forge, f)
		}
	}
	return rows.Err()
}
