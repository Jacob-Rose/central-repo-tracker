package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Users, roles and what each may see. See docs/multi-user.md.

const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

type User struct {
	ID          int64
	Username    string
	DisplayName string
	Role        string
	MustChange  bool // must choose a new password before anything else
	CreatedAt   int64
	LastLoginAt int64
	DisabledAt  int64
	Pending     bool // hasn't used their setup or reset link yet
	OrgView     bool // has "Show people in org" ticked
	Team        bool // there are other users
	TwoFactor   bool // signing in takes a code from their app too

	// Personal limits what this request reads to the user's own work, for
	// admins too (see viewAs).
	Personal bool
}

func (u *User) Admin() bool { return u != nil && u.Role == RoleAdmin }

// Label is how the user is named to people.
func (u *User) Label() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

func (u *User) Status() string {
	switch {
	case u.DisabledAt != 0:
		return "disabled"
	case u.Pending:
		return "waiting for their link to be opened"
	case u.MustChange:
		return "must change password"
	}
	return "active"
}

var usernameRE = regexp.MustCompile(`^[a-z0-9._-]{2,32}$`)

const usernameRule = "usernames are 2 to 32 characters: letters, digits, dot, dash and underscore"

const userCols = `u.id, u.username, u.display_name, u.role, u.must_change_password, u.created_at,
	u.last_login_at, COALESCE(u.disabled_at, 0), u.password_hash = '!', u.org_view, (SELECT COUNT(*) FROM users) > 1,
	EXISTS (SELECT 1 FROM user_totp t WHERE t.user_id = u.id AND t.enabled_at > 0)`

func scanUser(sc interface{ Scan(...any) error }, extra ...any) (*User, error) {
	u := &User{}
	err := sc.Scan(append([]any{&u.ID, &u.Username, &u.DisplayName, &u.Role, &u.MustChange, &u.CreatedAt,
		&u.LastLoginAt, &u.DisabledAt, &u.Pending, &u.OrgView, &u.Team, &u.TwoFactor}, extra...)...)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// userByID returns nil when there is no such user.
func (s *Server) userByID(ctx context.Context, id any) (*User, error) {
	u, err := scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Server) listUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+` FROM users u ORDER BY u.username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- who is asking ---

// Every authenticated request carries its user in the context, and the
// functions that read devices, checkouts, forge accounts and attention items
// limit themselves to what that user may see. A context without a user
// (background jobs, agents reporting in) sees everything.

const viewerKey ctxKey = 3

func withViewer(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, viewerKey, u)
}

// asSystem drops the viewer, for shared work a request sets off (a forge
// sync, comparing remotes) that must see every row.
func asSystem(ctx context.Context) context.Context { return withViewer(ctx, nil) }

func viewer(ctx context.Context) *User { u, _ := ctx.Value(viewerKey).(*User); return u }

// viewAs is the context for a page a signed-in user asked for. Unless they
// ticked "Show people in org", the pages that show work show only their own.
// That is a view, not a permission: it leaves out /admin, the API and
// everything that changes something, and tokens don't get it.
func viewAs(r *http.Request, u *User) context.Context {
	u.Personal = u.Team && !u.OrgView && safeMethod(r.Method) &&
		!strings.HasPrefix(r.URL.Path, "/admin") && !strings.HasPrefix(r.URL.Path, "/api/")
	return withViewer(r.Context(), u)
}

// setOrgView saves the "Show people in org" checkbox and goes back.
func (s *Server) setOrgView(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE users SET org_view = ? WHERE id = ?`,
		boolInt(r.FormValue("org") == "1"), viewer(r.Context()).ID); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, safeNext(r.FormValue("back")), http.StatusSeeOther)
}

// scope returns " AND (cond)" with its arguments when the viewer is a member
// or in their personal view, and nothing for admins and background jobs. Each ? in cond is the
// viewer's id.
func scope(ctx context.Context, cond string) (string, []any) {
	u := viewer(ctx)
	if u == nil || u.Can(PermEveryone) && !u.Personal {
		return "", nil
	}
	args := make([]any, strings.Count(cond, "?"))
	for i := range args {
		args[i] = u.ID
	}
	return " AND (" + cond + ")", args
}

const (
	ownDevice = `d.user_id = ?`
	// ownForge: the user's own forge accounts and the org-wide ones.
	ownForge = `a.user_id = ? OR a.user_id IS NULL`
)

// repoVisibleSQL is true when a user (? twice) has the repo whose id is the
// given column in their own space: they have, or had, a copy on one of their devices, or a
// forge account of theirs or an org-wide one lists it.
func repoVisibleSQL(col string) string {
	return `(EXISTS (SELECT 1 FROM checkouts vc JOIN devices vd ON vd.id = vc.device_id
			WHERE vc.repo_id = ` + col + ` AND vd.revoked_at IS NULL AND vd.user_id = ?)
		OR EXISTS (SELECT 1 FROM forge_repos vf JOIN forge_accounts va ON va.id = vf.account_id
			WHERE vf.repo_id = ` + col + ` AND (va.user_id = ? OR va.user_id IS NULL)))`
}

// repoVisibleTo reports whether the user has the repo in their own space;
// for admins this is narrower than what they may open.
func (s *Server) repoVisibleTo(ctx context.Context, uid, repoID int64) bool {
	var ok bool
	err := s.DB.QueryRowContext(ctx, `SELECT `+repoVisibleSQL("r.id")+` FROM repos r WHERE r.id = ?`, uid, uid, repoID).Scan(&ok)
	return err == nil && ok
}

// repoVisible reports whether the viewer may open the repo.
func (s *Server) repoVisible(ctx context.Context, repoID int64) bool {
	u := viewer(ctx)
	if u == nil || u.Can(PermEveryone) {
		return true
	}
	var org bool
	_ = s.DB.QueryRowContext(ctx, `SELECT org FROM repos WHERE id = ?`, repoID).Scan(&org)
	return org || s.repoVisibleTo(ctx, u.ID, repoID)
}

// canManageRepo reports whether the viewer may change what everyone sees of
// a repo (its name, archiving, dismissing its attention items): an admin, or
// a member whose personal repo nobody else has.
func (s *Server) canManageRepo(ctx context.Context, repoID int64) bool {
	u := viewer(ctx)
	if u == nil || u.Can(PermRepos) {
		return true
	}
	if !s.repoVisible(ctx, repoID) {
		return false
	}
	var shared bool
	err := s.DB.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM checkouts c JOIN devices d ON d.id = c.device_id
			WHERE c.repo_id = ?1 AND c.status != 'deleted' AND d.revoked_at IS NULL AND d.user_id IS NOT ?2)
		OR EXISTS (SELECT 1 FROM forge_repos f JOIN forge_accounts a ON a.id = f.account_id
			WHERE f.repo_id = ?1 AND a.user_id IS NOT ?2)
		OR EXISTS (SELECT 1 FROM repos WHERE id = ?1 AND org)`, repoID, u.ID).Scan(&shared)
	return err == nil && !shared
}

// --- per-user settings ---

var userSettingDefaults = map[string]string{"ntfy_url": "", "notify_min": "alert", "notify_all": ""}

func (s *Server) userSetting(ctx context.Context, uid int64, k string) string {
	var v string
	if s.DB.QueryRowContext(ctx, `SELECT v FROM user_settings WHERE user_id = ? AND k = ?`, uid, k).Scan(&v) == nil && v != "" {
		return v
	}
	return userSettingDefaults[k]
}

func setUserSetting(ctx context.Context, q execQuerier, uid int64, k, v string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO user_settings (user_id, k, v) VALUES (?, ?, ?)
		ON CONFLICT(user_id, k) DO UPDATE SET v = excluded.v`, uid, k, v)
	return err
}

// --- first start ---

// firstAdminSQL is the admin that STRAY_ADMIN_PASSWORD and settings pinned by
// the environment apply to.
const firstAdminSQL = `(SELECT id FROM users WHERE role = 'admin' AND disabled_at IS NULL ORDER BY id LIMIT 1)`

// NeedsAdminPassword reports whether the first admin has no password yet: a
// new server, one upgraded from before accounts, or a sanitized copy.
func NeedsAdminPassword(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id = `+firstAdminSQL+` AND password_hash = ''`).Scan(&n)
	return n > 0, err
}

// SetInitialAdminPassword gives the first admin its password if it has none.
// username names it ("" keeps the name it has). It returns the admin's
// username, "" if nothing was set.
func SetInitialAdminPassword(ctx context.Context, db *sql.DB, username, pw string) (string, error) {
	if need, err := NeedsAdminPassword(ctx, db); err != nil || !need {
		return "", err
	}
	if pw == "" {
		return "", errors.New("no admin password given")
	}
	username = strings.ToLower(strings.TrimSpace(username))
	if username != "" && !usernameRE.MatchString(username) {
		return "", fmt.Errorf("STRAY_ADMIN_USER %q: %s", username, usernameRule)
	}
	var name string
	err := db.QueryRowContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = 0, username = COALESCE(NULLIF(?, ''), username)
		WHERE id = `+firstAdminSQL+` AND password_hash = '' RETURNING username`, hashPassword(pw), username).Scan(&name)
	return name, err
}

// --- one-time links ---

const (
	setupLinkFor = 72 * time.Hour
	resetLinkFor = 24 * time.Hour
)

// newUserLink makes a one-time setup or reset path for the user, replacing
// any they had, locks their password until it is used and signs them out.
// by is the admin who asked (0: the command line).
func newUserLink(ctx context.Context, db *sql.DB, uid int64, purpose string, by int64) (string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	ttl := resetLinkFor
	if purpose == "setup" {
		ttl = setupLinkFor
	}
	tok := randomToken(32)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM user_tokens WHERE user_id = ?`, []any{uid}},
		{`INSERT INTO user_tokens (token_hash, user_id, purpose, created_by, expires_at) VALUES (?, ?, ?, ?, ?)`,
			[]any{hashToken(tok), uid, purpose, nullInt(by), time.Now().Add(ttl).Unix()}},
		{`UPDATE users SET password_hash = '!' WHERE id = ?`, []any{uid}},
		{`DELETE FROM sessions WHERE user_id = ?`, []any{uid}},
		{`DELETE FROM login_steps WHERE user_id = ?`, []any{uid}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return "", err
		}
	}
	return "/" + purpose + "/" + tok, tx.Commit()
}

// userForLink is the user a still-valid one-time token belongs to, or nil.
func (s *Server) userForLink(ctx context.Context, purpose, tok string) (*User, error) {
	u, err := scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM user_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND t.purpose = ? AND t.used_at IS NULL AND t.expires_at > ? AND u.disabled_at IS NULL`,
		hashToken(tok), purpose, time.Now().Unix()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// --- command line: strayd admin … ---

// AdminCommand runs `strayd admin <args>` against the database, for an admin
// who is locked out. It needs shell access to the server.
func AdminCommand(ctx context.Context, db *sql.DB, args []string, out interface{ Write([]byte) (int, error) }) error {
	s := &Server{DB: db}
	switch {
	case len(args) == 1 && args[0] == "list-users":
		us, err := s.listUsers(ctx)
		if err != nil {
			return err
		}
		for _, u := range us {
			fmt.Fprintf(out, "%-32s %-7s %s\n", u.Username, u.Role, u.Status())
		}
		return nil
	case len(args) == 2 && args[0] == "reset-password":
		var id int64
		if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE username = ?`, args[1]).Scan(&id); err != nil {
			return fmt.Errorf("no user %q (see: strayd admin list-users)", args[1])
		}
		// Break glass: a disabled account works again too.
		if _, err := db.ExecContext(ctx, `UPDATE users SET disabled_at = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		path, err := newUserLink(ctx, db, id, "reset", 0)
		if err != nil {
			return err
		}
		_, _ = db.ExecContext(ctx, `INSERT INTO audit_log (at, action, target, detail) VALUES (?, 'user.reset', ?, 'from the command line')`,
			time.Now().Unix(), args[1])
		base := strings.TrimSuffix(getSetting(ctx, db, "public_url"), "/")
		if base == "" {
			base = "http://<this server>"
		}
		fmt.Fprintf(out, "Open this once, within %d hours, to choose a new password for %s:\n%s%s\n", int(resetLinkFor.Hours()), args[1], base, path)
		return nil
	case len(args) == 2 && args[0] == "reset-two-factor":
		var id int64
		if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE username = ?`, args[1]).Scan(&id); err != nil {
			return fmt.Errorf("no user %q (see: strayd admin list-users)", args[1])
		}
		if err := s.inTx(ctx, func(tx *sql.Tx) error { return removeTwoFactor(ctx, tx, id) }); err != nil {
			return err
		}
		_, _ = db.ExecContext(ctx, `INSERT INTO audit_log (at, action, target, detail) VALUES (?, 'two-factor.reset', ?, 'from the command line')`,
			time.Now().Unix(), args[1])
		fmt.Fprintf(out, "%s signs in with only their password now.\n", args[1])
		return nil
	}
	return errors.New("usage: strayd admin list-users | strayd admin reset-password <username> | strayd admin reset-two-factor <username>")
}

// --- audit log ---

const auditKeep = 10000 // rows

// audit records an admin action or a failed login. actor 0: nobody signed in.
func (s *Server) audit(r *http.Request, actor int64, action, target, detail string) {
	ctx := context.WithoutCancel(r.Context())
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, target, ip, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		time.Now().Unix(), nullInt(actor), action, target, clientIP(r), detail); err != nil {
		s.Log.Error("audit", "action", action, "err", err)
		return
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM audit_log WHERE id <= (SELECT MAX(id) FROM audit_log) - ?`, auditKeep)
}

// --- login throttling ---

// throttle slows down password guessing: after some free failures each
// further one doubles the wait, up to five minutes. In memory only.
type throttle struct {
	mu sync.Mutex
	m  map[string]*failures
}

type failures struct {
	n     int
	last  time.Time
	until time.Time
}

const (
	throttleMax = 5 * time.Minute
	// Free failures per username from one address, and per address in all.
	// The second is higher: an office shares one address, and so does everyone
	// behind a proxy that isn't trusted (clientaddr.go).
	freePerUser = 4
	freePerIP   = 30
)

func (t *throttle) wait(keys ...string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	var d time.Duration
	for _, k := range keys {
		if f := t.m[k]; f != nil {
			d = max(d, time.Until(f.until))
		}
	}
	return d
}

func (t *throttle) fail(key string, free int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.m == nil {
		t.m = map[string]*failures{}
	}
	if len(t.m) > 5000 {
		for k, f := range t.m {
			if now.Sub(f.last) > throttleMax {
				delete(t.m, k)
			}
		}
	}
	f := t.m[key]
	if f == nil || now.Sub(f.last) > time.Hour {
		f = &failures{}
		t.m[key] = f
	}
	f.n++
	f.last = now
	if over := f.n - free; over > 0 {
		f.until = now.Add(min(time.Second<<min(over-1, 10), throttleMax))
	}
}

func (t *throttle) clear(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, key)
}
