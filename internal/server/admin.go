package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// /admin: users, for admins. See docs/multi-user.md.

// recentPassword: how long after entering their password an admin can do
// destructive things without entering it again.
const recentPassword = 15 * time.Minute

type adminUserRow struct {
	*User
	Devices  int
	LastSeen int64
}

type auditRow struct {
	At                                int64
	Actor, Action, Target, IP, Detail string
}

type adminData struct {
	Users  []adminUserRow
	Audit  []auditRow
	Action string // audit filter
	Who    string // audit filter: a username, as actor or target
	Error  string
	Link   string // a new user's setup link, shown once
	LinkTo string

	Requests    []repoRequest
	Permissions []permissionRow
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) { s.renderAdmin(w, r, adminData{}) }

func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, d adminData) {
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+`,
			(SELECT COUNT(*) FROM devices d WHERE d.user_id = u.id AND d.revoked_at IS NULL),
			(SELECT COALESCE(MAX(last_seen), 0) FROM devices d WHERE d.user_id = u.id AND d.revoked_at IS NULL)
		FROM users u ORDER BY u.username`)
	if err != nil {
		s.fail(w, err)
		return
	}
	for rows.Next() {
		var x adminUserRow
		if x.User, err = scanUser(rows, &x.Devices, &x.LastSeen); err != nil {
			rows.Close()
			s.fail(w, err)
			return
		}
		d.Users = append(d.Users, x)
	}
	rows.Close()
	if d.Requests, err = s.listRequests(ctx); err != nil {
		s.fail(w, err)
		return
	}
	d.Permissions = permissionTable()
	d.Action, d.Who = r.URL.Query().Get("action"), strings.TrimSpace(r.URL.Query().Get("who"))
	q, args := `SELECT l.at, COALESCE(u.username, ''), l.action, l.target, l.ip, l.detail
		FROM audit_log l LEFT JOIN users u ON u.id = l.actor WHERE 1=1`, []any{}
	if d.Action != "" {
		q, args = q+` AND l.action = ?`, append(args, d.Action)
	}
	if d.Who != "" {
		q, args = q+` AND (u.username = ? OR l.target = ? COLLATE NOCASE)`, append(args, d.Who, d.Who)
	}
	rows, err = s.DB.QueryContext(ctx, q+` ORDER BY l.id DESC LIMIT 200`, args...)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.At, &a.Actor, &a.Action, &a.Target, &a.IP, &a.Detail); err != nil {
			s.fail(w, err)
			return
		}
		d.Audit = append(d.Audit, a)
	}
	s.render(w, r, "admin", "Users", d)
}

// --- entering the password again ---

// confirmed reports whether the admin entered their password recently. If
// not, it sends them to do so; they then repeat what they were doing.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, back string) bool {
	var at int64
	_ = s.DB.QueryRowContext(r.Context(), `SELECT auth_at FROM sessions WHERE token_hash = ?`, sessionHash(r)).Scan(&at)
	if time.Since(time.Unix(at, 0)) < recentPassword {
		return true
	}
	http.Redirect(w, r, "/admin/confirm?next="+url.QueryEscape(back), http.StatusSeeOther)
	return false
}

func (s *Server) confirmPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "confirm", "Confirm it's you", map[string]string{"Next": safeNext(r.URL.Query().Get("next"))})
}

func (s *Server) confirmSubmit(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.FormValue("next"))
	u, wait, err := s.checkLogin(r, viewer(r.Context()).Username, r.FormValue("password"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if u == nil {
		problem := "Wrong password."
		if wait > 0 {
			problem = "Too many attempts. Wait a few minutes."
		}
		s.render(w, r, "confirm", "Confirm it's you", map[string]string{"Next": next, "Error": problem})
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE sessions SET auth_at = ? WHERE token_hash = ?`, time.Now().Unix(), sessionHash(r)); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, next+"?flash="+url.QueryEscape("Confirmed. Now repeat what you were doing."), http.StatusSeeOther)
}

// --- users ---

// linkURL is the full address of a one-time path.
func (s *Server) linkURL(r *http.Request, path string) string {
	if base := strings.TrimSuffix(s.setting(r.Context(), "public_url"), "/"); base != "" {
		return base + path
	}
	return requestBase(r) + path
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	role := r.FormValue("role")
	if role != RoleAdmin {
		role = RoleMember
	}
	if !usernameRE.MatchString(name) {
		s.renderAdmin(w, r, adminData{Error: strings.ToUpper(usernameRule[:1]) + usernameRule[1:] + "."})
		return
	}
	if role == RoleAdmin && !s.confirmed(w, r, "/admin") {
		return
	}
	display := strings.TrimSpace(r.FormValue("display_name"))
	if rs := []rune(display); len(rs) > 60 {
		display = string(rs[:60])
	}
	var id int64
	err := s.DB.QueryRowContext(ctx, `INSERT INTO users (username, display_name, role, password_hash, created_at)
		VALUES (?, ?, ?, '!', ?) ON CONFLICT DO NOTHING RETURNING id`, name, display, role, time.Now().Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		s.renderAdmin(w, r, adminData{Error: "There is already a user named " + name + "."})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	path, err := newUserLink(ctx, s.DB, id, "setup", viewer(ctx).ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, viewer(ctx).ID, "user.create", name, role)
	s.renderAdmin(w, r, adminData{Link: s.linkURL(r, path), LinkTo: name})
}

type userPageData struct {
	For     *User
	Self    bool
	Devices []Device
	Others  []*User // who devices can move to
	Error   string
	Link    string // one-time link, shown once
	Setup   bool   // Link is for setup rather than reset
	Code    string // enrollment code, shown once
	Expires string
	Server  string
	Temp    string // temporary password, shown once
}

// targetUser is the user in the path; it answers 404 if there is none.
func (s *Server) targetUser(w http.ResponseWriter, r *http.Request) *User {
	u, err := s.userByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return nil
	}
	if u == nil {
		http.NotFound(w, r)
	}
	return u
}

func (s *Server) userPage(w http.ResponseWriter, r *http.Request) {
	if u := s.targetUser(w, r); u != nil {
		s.renderUser(w, r, u, userPageData{})
	}
}

func (s *Server) renderUser(w http.ResponseWriter, r *http.Request, u *User, d userPageData) {
	ctx := r.Context()
	d.For, d.Self = u, u.ID == viewer(ctx).ID
	devs, err := s.loadDevices(ctx, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, x := range devs {
		if x.UserID == u.ID {
			d.Devices = append(d.Devices, x)
		}
	}
	us, err := s.listUsers(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, o := range us {
		if o.ID != u.ID && o.DisabledAt == 0 {
			d.Others = append(d.Others, o)
		}
	}
	d.Server, _ = s.enrollServerURL(r)
	s.render(w, r, "user", u.Label(), d)
}

func userPath(u *User) string { return "/admin/users/" + itoa(u.ID) }

// changeUser starts a destructive action on the user in the path: not on
// yourself, and only with a recently entered password.
func (s *Server) changeUser(w http.ResponseWriter, r *http.Request) *User {
	u := s.targetUser(w, r)
	if u == nil {
		return nil
	}
	if u.ID == viewer(r.Context()).ID {
		s.renderUser(w, r, u, userPageData{Error: "You can't do that to your own account. Another admin can."})
		return nil
	}
	if !s.confirmed(w, r, userPath(u)) {
		return nil
	}
	return u
}

// resetUser makes a reset link, or with mode=temp a temporary password that
// must be changed at the next sign-in. Either way the old password stops
// working and the user is signed out.
func (s *Server) resetUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	d := userPageData{}
	how := "link"
	if r.FormValue("mode") == "temp" {
		how = "temporary password"
		d.Temp = randomToken(10)
		if err := setPassword(ctx, s.DB, u.ID, hashPassword(d.Temp), true); err != nil {
			s.fail(w, err)
			return
		}
	} else {
		purpose := "reset"
		if u.Pending && u.LastLoginAt == 0 {
			purpose, d.Setup = "setup", true
		}
		path, err := newUserLink(ctx, s.DB, u.ID, purpose, viewer(ctx).ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		d.Link = s.linkURL(r, path)
	}
	s.audit(r, viewer(ctx).ID, "user.reset", u.Username, how)
	if u, _ = s.userByID(ctx, u.ID); u != nil {
		s.renderUser(w, r, u, d)
	}
}

// renameUser gives someone else another username.
func (s *Server) renameUser(w http.ResponseWriter, r *http.Request) {
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	problem, err := s.rename(r, u, r.FormValue("new_username"))
	if err == nil && problem != "" {
		s.renderUser(w, r, u, userPageData{Error: problem})
		return
	}
	s.finish(w, r, u, err, userPath(u), "Renamed. Tell them: they sign in with the new name.")
}

var errLastAdmin = errors.New("last admin")

// withoutLastAdmin runs fn in a transaction and undoes it if it leaves no
// admin who can sign in.
func (s *Server) withoutLastAdmin(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND disabled_at IS NULL
		AND password_hash NOT IN ('', '!')`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errLastAdmin
	}
	return tx.Commit()
}

// finish answers after a change to a user.
func (s *Server) finish(w http.ResponseWriter, r *http.Request, u *User, err error, to, flash string) {
	switch {
	case errors.Is(err, errLastAdmin):
		s.renderUser(w, r, u, userPageData{Error: "This is the last admin who can sign in. Make another one first."})
	case err != nil:
		s.fail(w, err)
	default:
		s.Changed()
		http.Redirect(w, r, to+"?flash="+url.QueryEscape(flash), http.StatusSeeOther)
	}
}

func (s *Server) setUserRole(w http.ResponseWriter, r *http.Request) {
	role := r.FormValue("role")
	if role != RoleAdmin && role != RoleMember {
		http.Error(w, "role must be admin or member", http.StatusBadRequest)
		return
	}
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	err := s.withoutLastAdmin(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, role, u.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID)
		return err
	})
	if err == nil {
		s.audit(r, viewer(ctx).ID, "user.role", u.Username, role)
	}
	s.finish(w, r, u, err, userPath(u), u.Label()+" is now a "+role+" and was signed out.")
}

// disableUser blocks the user's logins, devices and tokens (disable=1), or
// lets them back in.
func (s *Server) disableUser(w http.ResponseWriter, r *http.Request) {
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	var at any
	action, flash := "user.enable", u.Label()+" can sign in again."
	if r.FormValue("disable") == "1" {
		at, action, flash = time.Now().Unix(), "user.disable", u.Label()+" is disabled: no sign-in, and their devices are refused."
	}
	err := s.withoutLastAdmin(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled_at = ? WHERE id = ?`, at, u.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID)
		return err
	})
	if err == nil {
		s.audit(r, viewer(ctx).ID, action, u.Username, "")
	}
	s.finish(w, r, u, err, userPath(u), flash)
}

// deleteUser removes the user with their forge accounts, tokens and
// settings. Their devices go to another user (devices=<id>), or are removed
// with everything they reported (devices=remove).
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	what := r.FormValue("devices")
	var heir *User
	if what != "remove" {
		var err error
		if heir, err = s.userByID(ctx, what); err != nil {
			s.fail(w, err)
			return
		}
		if heir == nil || heir.ID == u.ID {
			s.renderUser(w, r, u, userPageData{Error: "Choose what happens to their devices."})
			return
		}
	}
	err := s.withoutLastAdmin(ctx, func(tx *sql.Tx) error {
		detail := "devices removed"
		if heir != nil {
			detail = "devices moved to " + heir.Username
			if _, err := tx.ExecContext(ctx, `UPDATE devices SET user_id = ? WHERE user_id = ?`, heir.ID, u.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE attention_items SET user_id = ? WHERE user_id = ?`, heir.ID, u.ID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE user_id = ?`, u.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM attention_items WHERE user_id = ?`, u.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID); err != nil {
			return err
		}
		if err := dropEmptyRepos(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, target, ip, detail) VALUES (?, ?, 'user.delete', ?, ?, ?)`,
			time.Now().Unix(), viewer(ctx).ID, u.Username, clientIP(r), detail)
		return err
	})
	s.finish(w, r, u, err, "/admin", u.Label()+" was deleted.")
}

func (s *Server) endUserSessions(w http.ResponseWriter, r *http.Request) {
	u := s.targetUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, viewer(ctx).ID, "user.signout", u.Username, "")
	http.Redirect(w, r, userPath(u)+"?flash=Signed+out+everywhere", http.StatusSeeOther)
}

func (s *Server) enrollCodeFor(w http.ResponseWriter, r *http.Request) {
	u := s.targetUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	code, exp, err := s.createEnrollCode(ctx, u.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, viewer(ctx).ID, "device.code", u.Username, "")
	s.renderUser(w, r, u, userPageData{Code: code, Expires: exp.Format("15:04")})
}

// moveDevice gives a device, and what it reported, to another user.
func (s *Server) moveDevice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	to, err := s.userByID(ctx, r.FormValue("user"))
	if err != nil {
		s.fail(w, err)
		return
	}
	var name string
	if to == nil || s.DB.QueryRowContext(ctx, `UPDATE devices SET user_id = ? WHERE id = ? RETURNING name`, to.ID, r.PathValue("id")).Scan(&name) != nil {
		http.NotFound(w, r)
		return
	}
	s.audit(r, viewer(ctx).ID, "device.move", name, "to "+to.Username)
	s.Changed() // the rules move its attention items
	http.Redirect(w, r, userPath(to)+"?flash="+url.QueryEscape(name+" moved to "+to.Label()+"."), http.StatusSeeOther)
}
