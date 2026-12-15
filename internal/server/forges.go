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
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// --- token encryption (AES-256-GCM) ---

func (s *Server) aead() (cipher.AEAD, error) {
	k := sha256.Sum256(s.SecretKey)
	b, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func (s *Server) seal(plain string) ([]byte, error) {
	g, err := s.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	_, _ = rand.Read(nonce)
	return g.Seal(nonce, nonce, []byte(plain), []byte("forge-token")), nil
}

func (s *Server) open(enc []byte) (string, error) {
	g, err := s.aead()
	if err != nil {
		return "", err
	}
	if len(enc) < g.NonceSize() {
		return "", errors.New("bad ciphertext")
	}
	p, err := g.Open(nil, enc[:g.NonceSize()], enc[g.NonceSize():], []byte("forge-token"))
	if err != nil {
		return "", errors.New("cannot decrypt forge token (was RT_SECRET_KEY / secret.key changed?)")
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
}

func (s *Server) forgeAccounts(ctx context.Context) ([]ForgeAccount, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id, a.kind, a.base_url, a.host, a.username, a.last_sync, a.last_error,
		(SELECT COUNT(*) FROM forge_repos r WHERE r.account_id = a.id) FROM forge_accounts a ORDER BY a.host`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ForgeAccount
	for rows.Next() {
		var a ForgeAccount
		if err := rows.Scan(&a.ID, &a.Kind, &a.BaseURL, &a.Host, &a.Username, &a.LastSync, &a.LastError, &a.Repos); err != nil {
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
	s.render(w, r, "forges", "Forges", map[string]any{"Accounts": accs, "Error": r.URL.Query().Get("error")})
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
	res, err := s.DB.ExecContext(ctx, `INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		kind, base, host, user, enc, time.Now().Unix())
	if err != nil {
		s.fail(w, err)
		return
	}
	id, _ := res.LastInsertId()
	go s.syncAccountLogged(context.WithoutCancel(ctx), id)
	http.Redirect(w, r, "/forges?flash="+url.QueryEscape("Connected as "+user+" on "+host+". Syncing…"), http.StatusSeeOther)
}

func (s *Server) deleteForge(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM forge_accounts WHERE id = ?`, r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/forges?flash=Removed", http.StatusSeeOther)
}

func (s *Server) syncForgeNow(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	go s.syncAccountLogged(context.WithoutCancel(r.Context()), id)
	http.Redirect(w, r, "/forges?flash=Sync+started", http.StatusSeeOther)
}

// --- sync ---

func (s *Server) syncAccountLogged(ctx context.Context, id int64) {
	s.forgeMu.Lock()
	defer s.forgeMu.Unlock()
	err := s.syncAccount(ctx, id)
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
	var refresh []need

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keep := map[string]bool{}
	for _, r := range repos {
		keep[r.FullName] = true
		norm := gitx.NormalizeRemote(r.HTMLURL, nil)
		if norm == "" {
			continue
		}
		urls := []string{norm}
		if ssh := gitx.NormalizeRemote(r.SSHURL, nil); ssh != "" && ssh != norm {
			urls = append(urls, ssh)
		}
		// A pull mirror is the same project as what it mirrors.
		if orig := gitx.NormalizeRemote(r.OriginalURL, nil); orig != "" && orig != norm {
			urls = append(urls, orig)
		}
		repoID, err := s.repoForURLs(ctx, tx, urls, nameFromFull(r.FullName))
		if err != nil {
			return err
		}
		var frID, branchesAt int64
		err = tx.QueryRowContext(ctx, `INSERT INTO forge_repos (account_id, repo_id, full_name, norm_url, html_url, default_branch,
				description, private, archived, fork, mirror, pushed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, full_name) DO UPDATE SET repo_id = excluded.repo_id, norm_url = excluded.norm_url,
				html_url = excluded.html_url, default_branch = excluded.default_branch, description = excluded.description,
				private = excluded.private, archived = excluded.archived, fork = excluded.fork, mirror = excluded.mirror,
				pushed_at = excluded.pushed_at
			RETURNING id, branches_at`,
			acc.ID, repoID, r.FullName, norm, r.HTMLURL, r.DefaultBranch, r.Description,
			boolInt(r.Private), boolInt(r.Archived), boolInt(r.Fork), boolInt(r.Mirror), r.PushedAt).Scan(&frID, &branchesAt)
		if err != nil {
			return err
		}
		if branchesAt == 0 || branchesAt != r.PushedAt {
			refresh = append(refresh, need{frID, r.FullName, r.PushedAt})
		}
	}
	// Forget repos that are gone from the account.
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
	if err := tx.Commit(); err != nil {
		return err
	}

	var firstErr error
	for _, n := range refresh {
		if err := s.refreshBranches(ctx, f, n.id, n.fullName, n.pushedAt); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", n.fullName, err)
		}
	}
	return firstErr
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
// repos that turn out to be the same, and records the identities.
func (s *Server) repoForURLs(ctx context.Context, tx *sql.Tx, urls []string, name string) (int64, error) {
	ids, err := lookupIdentities(ctx, tx, "remote_url", urls)
	if err != nil {
		return 0, err
	}
	var target int64
	if len(ids) == 0 {
		if target, err = createRepo(ctx, tx, name); err != nil {
			return 0, err
		}
	} else {
		target = ids[0]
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

func nameFromFull(full string) string {
	if i := strings.LastIndex(full, "/"); i >= 0 {
		return full[i+1:]
	}
	return full
}

// pollForges syncs every account whose poll interval has passed.
func (s *Server) pollForges(ctx context.Context) {
	every := int64(s.settingInt(ctx, "forge_poll_minutes")) * 60
	accs, err := s.forgeAccounts(ctx)
	if err != nil {
		return
	}
	for _, a := range accs {
		if time.Now().Unix()-a.LastSync >= every {
			s.syncAccountLogged(ctx, a.ID)
		}
	}
}

// --- compare local branches with the forge ---

type forgeRef struct {
	id       int64
	account  int64
	host     string
	fullName string
	norm     string
}

func (s *Server) forgeRefsByURL(ctx context.Context) (map[string]forgeRef, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT fr.id, fr.account_id, a.host, fr.full_name, fr.norm_url
		FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]forgeRef{}
	for rows.Next() {
		var f forgeRef
		if err := rows.Scan(&f.id, &f.account, &f.host, &f.fullName, &f.norm); err != nil {
			return nil, err
		}
		m[f.norm] = f
	}
	return m, rows.Err()
}

func upstreamURL(s *proto.Snapshot) string {
	if s.Upstream == nil {
		return ""
	}
	for _, r := range s.RepoHints.Remotes {
		if r.Name == s.Upstream.Remote {
			return r.URL
		}
	}
	return ""
}

func (s *Server) branchOID(ctx context.Context, frID int64, name string) (string, bool) {
	var oid string
	err := s.DB.QueryRowContext(ctx, `SELECT oid FROM forge_branches WHERE forge_repo_id = ? AND name = ?`, frID, name).Scan(&oid)
	return oid, err == nil
}

type cmpResult struct {
	ahead, behind int
	found         bool
	ok            bool // cached
}

func (s *Server) cachedCompare(ctx context.Context, frID int64, base, head string) cmpResult {
	var r cmpResult
	var found int
	err := s.DB.QueryRowContext(ctx, `SELECT ahead, behind, found FROM compare_cache WHERE forge_repo_id = ? AND base = ? AND head = ?`,
		frID, base, head).Scan(&r.ahead, &r.behind, &found)
	r.found, r.ok = found == 1, err == nil
	return r
}

// attachForge fills Checkout.Forge from cached forge data (no API calls).
func (s *Server) attachForge(ctx context.Context, cos []*Checkout) error {
	refs, err := s.forgeRefsByURL(ctx)
	if err != nil || len(refs) == 0 {
		return err
	}
	for _, c := range cos {
		u := upstreamURL(&c.Snap)
		fr, ok := refs[u]
		if !ok || c.Snap.Head.OID == "" {
			continue
		}
		fc := &ForgeCompare{Forge: fr.host + "/" + fr.fullName, Branch: c.Snap.Upstream.Branch, Known: true}
		c.Forge = fc
		f, ok := s.branchOID(ctx, fr.id, fc.Branch)
		if !ok {
			fc.Missing = true
			continue
		}
		fc.OID = f
		local := c.Snap.Head.OID
		if local == f {
			fc.InSync = true
			continue
		}
		r := s.cachedCompare(ctx, fr.id, f, local)
		switch {
		case !r.ok:
			fc.Known = false // compare job hasn't run yet
		case r.found:
			fc.LocalAhead, fc.LocalBehind = r.ahead, r.behind
		default:
			// The local commit isn't on the forge: it's ahead by its unpushed
			// commits; behind by what the forge gained since the last fetch.
			fc.LocalAhead = c.Snap.Upstream.Ahead
			if up := c.Snap.Upstream.OID; up != "" && up != f {
				if r2 := s.cachedCompare(ctx, fr.id, up, f); r2.ok && r2.found {
					fc.LocalBehind = r2.ahead + c.Snap.Upstream.Behind
				}
			} else {
				fc.LocalBehind = c.Snap.Upstream.Behind
			}
		}
	}
	return nil
}

// runCompares fills compare_cache for checkouts whose branch differs from the
// forge. Bounded per run to stay gentle on API rate limits.
func (s *Server) runCompares(ctx context.Context) {
	refs, err := s.forgeRefsByURL(ctx)
	if err != nil || len(refs) == 0 {
		return
	}
	cos, err := s.loadCheckouts(ctx, 0, false)
	if err != nil {
		return
	}
	clients := map[int64]forge.Forge{}
	budget := 30
	call := func(fr forgeRef, base, head string) {
		if budget <= 0 || base == "" || head == "" || base == head {
			return
		}
		if r := s.cachedCompare(ctx, fr.id, base, head); r.ok {
			return
		}
		cl, ok := clients[fr.account]
		if !ok {
			cl, _, err = s.forgeClient(ctx, fr.account)
			if err != nil {
				return
			}
			clients[fr.account] = cl
		}
		budget--
		cmp, err := cl.Compare(ctx, fr.fullName, base, head)
		found := 1
		if errors.Is(err, forge.ErrNotFound) {
			found = 0
		} else if err != nil {
			s.Log.Warn("compare", "repo", fr.fullName, "err", err)
			return
		}
		_, _ = s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO compare_cache (forge_repo_id, base, head, ahead, behind, found, fetched_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, fr.id, base, head, cmp.Ahead, cmp.Behind, found, time.Now().Unix())
	}
	for _, c := range cos {
		fr, ok := refs[upstreamURL(&c.Snap)]
		if !ok {
			continue
		}
		f, ok := s.branchOID(ctx, fr.id, c.Snap.Upstream.Branch)
		if !ok || f == c.Snap.Head.OID {
			continue
		}
		call(fr, f, c.Snap.Head.OID)
		if r := s.cachedCompare(ctx, fr.id, f, c.Snap.Head.OID); r.ok && !r.found {
			call(fr, c.Snap.Upstream.OID, f)
		}
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM compare_cache WHERE fetched_at < ?`, time.Now().Add(-30*24*time.Hour).Unix())
}

func (s *Server) attachForgeRepos(ctx context.Context, repos map[int64]*Repo) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT fr.repo_id, a.host, fr.full_name, fr.html_url, fr.default_branch,
		fr.private, fr.archived, fr.fork, fr.pushed_at
		FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id WHERE fr.repo_id IS NOT NULL ORDER BY a.host`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var f ForgeRepo
		var priv, arch, fork int
		if err := rows.Scan(&id, &f.Host, &f.FullName, &f.URL, &f.DefaultBranch, &priv, &arch, &fork, &f.PushedAt); err != nil {
			return err
		}
		f.Private, f.Archived, f.Fork = priv == 1, arch == 1, fork == 1
		if r := repos[id]; r != nil {
			r.Forge = append(r.Forge, f)
		}
	}
	return rows.Err()
}
