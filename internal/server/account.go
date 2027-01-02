package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Signing in, one-time links and each user's own page (/account).

// safeNext keeps a redirect target on this server.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}
	return next
}

// soleUser is the username when the server has only one account.
func (s *Server) soleUser(ctx context.Context) string {
	us, err := s.listUsers(ctx)
	if err != nil || len(us) != 1 {
		return ""
	}
	return us[0].Username
}

// prefill is the username the sign-in form comes with: the default one while
// it is the only account. One that was chosen isn't told to strangers.
func (s *Server) prefill(ctx context.Context) string {
	if s.soleUser(ctx) == "admin" {
		return "admin"
	}
	return ""
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.renderLogin(w, r, r.URL.Query().Get("next"), s.prefill(r.Context()), "")
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, next, username, problem string) {
	s.render(w, r, "login", "Sign in", map[string]string{"Next": next, "Username": username, "Error": problem})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	next := safeNext(r.FormValue("next"))
	name := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	u, wait, err := s.checkLogin(r, name, r.FormValue("password"))
	switch {
	case err != nil:
		s.fail(w, err)
	case wait > 0:
		w.Header().Set("Retry-After", itoa(int64(math.Ceil(wait.Seconds()))))
		s.renderLogin(w, r, next, name, fmt.Sprintf("Too many attempts. Try again in %s.", wait.Round(time.Second)+time.Second))
	case u == nil:
		time.Sleep(500 * time.Millisecond)
		s.renderLogin(w, r, next, name, "Wrong username or password.")
	default:
		if err := s.newSession(ctx, w, r, u.ID); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
}

// checkLogin returns the user if the password is right, or how long to wait
// if there were too many failures. The answer doesn't tell a wrong username
// from a wrong password or a disabled account.
func (s *Server) checkLogin(r *http.Request, name, pw string) (*User, time.Duration, error) {
	ctx := r.Context()
	ip := throttleAddr(r)
	if len(name) > 64 {
		name = name[:64]
	}
	userKey, ipKey := name+"\x00"+ip, ip
	// One at a time, so a burst can't get past the throttle or use up memory.
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if d := s.logins.wait(userKey, ipKey); d > 0 {
		return nil, d, nil
	}
	var phc string
	u, err := scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+`, u.password_hash FROM users u
		WHERE u.username = ? AND u.disabled_at IS NULL`, name), &phc)
	if err != nil || !strings.HasPrefix(phc, "$") {
		u, phc = nil, decoyHash()
	}
	if len(pw) <= maxPassword && verifyPassword(phc, pw) && u != nil {
		s.logins.clear(userKey)
		return u, 0, nil
	}
	s.logins.fail(userKey, freePerUser)
	s.logins.fail(ipKey, freePerIP)
	s.audit(r, 0, "login.fail", name, "")
	return nil, 0, nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if h := sessionHash(r); h != "" {
		_, _ = s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, h)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- setup and reset links ---

func (s *Server) renderLink(w http.ResponseWriter, r *http.Request, purpose string, u *User, problem string) {
	least := minPassword
	if u.Admin() {
		least = minAdminPassword
	}
	s.render(w, r, "setup", "Choose a password", map[string]any{"For": u, "Setup": purpose == "setup", "Error": problem, "Min": least})
}

// linkPage shows the form for a one-time link. Opening it doesn't use it up:
// chat apps fetch links to preview them.
func (s *Server) linkPage(purpose string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.userForLink(r.Context(), purpose, r.PathValue("token"))
		if err != nil {
			s.fail(w, err)
			return
		}
		s.renderLink(w, r, purpose, u, "")
	}
}

func (s *Server) linkSubmit(purpose string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if o := r.Header.Get("Origin"); o != "" && !sameOrigin(o, r) {
			httpError(w, http.StatusForbidden, "cross-origin request")
			return
		}
		tok := r.PathValue("token")
		u, err := s.userForLink(ctx, purpose, tok)
		if err != nil {
			s.fail(w, err)
			return
		}
		if u == nil {
			s.renderLink(w, r, purpose, nil, "")
			return
		}
		pw := r.FormValue("password")
		problem := passwordProblem(u, pw)
		if problem == "" && pw != r.FormValue("again") {
			problem = "The two passwords don't match."
		}
		if problem != "" {
			s.renderLink(w, r, purpose, u, problem)
			return
		}
		phc := hashPassword(pw)
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			s.fail(w, err)
			return
		}
		defer tx.Rollback()
		// Using it up is what decides between two submissions of one link.
		res, err := tx.ExecContext(ctx, `UPDATE user_tokens SET used_at = ? WHERE token_hash = ? AND used_at IS NULL`, time.Now().Unix(), hashToken(tok))
		if err != nil {
			s.fail(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n != 1 {
			s.renderLink(w, r, purpose, nil, "")
			return
		}
		if err := setPassword(ctx, tx, u.ID, phc, false); err != nil {
			s.fail(w, err)
			return
		}
		if err := tx.Commit(); err != nil {
			s.fail(w, err)
			return
		}
		s.audit(r, u.ID, "password.set", u.Username, "with a "+purpose+" link")
		if err := s.newSession(ctx, w, r, u.ID); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// setPassword stores a hash, signs the user out everywhere and voids any
// one-time link still open.
func setPassword(ctx context.Context, q execQuerier, uid int64, phc string, mustChange bool) error {
	if _, err := q.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = ? WHERE id = ?`, phc, boolInt(mustChange), uid); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = ? AND used_at IS NULL`, uid); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, uid)
	return err
}

// --- /account ---

type accountSession struct {
	CreatedAt, ExpiresAt int64
	IP                   string
	Current              bool
}

type accountData struct {
	NtfyURL, NotifyMin string
	NotifyAll          bool
	Sessions           []accountSession
	Tokens             []APIToken
	NewToken           string // just created, shown once
	Error              string
	Min                int // shortest password allowed
}

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, accountData{})
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, d accountData) {
	ctx := r.Context()
	me := viewer(ctx)
	d.NtfyURL = s.userSetting(ctx, me.ID, "ntfy_url")
	d.NotifyMin = s.userSetting(ctx, me.ID, "notify_min")
	d.NotifyAll = s.userSetting(ctx, me.ID, "notify_all") == "1"
	d.Min = minPassword
	if me.Admin() {
		d.Min = minAdminPassword
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT created_at, expires_at, ip, token_hash = ? FROM sessions
		WHERE user_id = ? AND expires_at > ? ORDER BY created_at DESC`, sessionHash(r), me.ID, time.Now().Unix())
	if err != nil {
		s.fail(w, err)
		return
	}
	for rows.Next() {
		var x accountSession
		if err := rows.Scan(&x.CreatedAt, &x.ExpiresAt, &x.IP, &x.Current); err != nil {
			rows.Close()
			s.fail(w, err)
			return
		}
		d.Sessions = append(d.Sessions, x)
	}
	rows.Close()
	if d.Tokens, err = s.apiTokens(ctx, me.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "account", "Account", d)
}

func (s *Server) saveAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	name := strings.TrimSpace(r.FormValue("display_name"))
	if rs := []rune(name); len(rs) > 60 {
		name = string(rs[:60])
	}
	ntfy := strings.TrimSpace(r.FormValue("ntfy_url"))
	if ntfy != "" && !webURL(ntfy) {
		s.renderAccount(w, r, accountData{Error: "The ntfy topic must be an http or https URL. Nothing was saved."})
		return
	}
	min := r.FormValue("notify_min")
	if _, ok := sevRank[min]; !ok {
		min = userSettingDefaults["notify_min"]
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE users SET display_name = ? WHERE id = ?`,
		name, me.ID); err != nil {
		s.fail(w, err)
		return
	}
	set := map[string]string{"ntfy_url": ntfy, "notify_min": min}
	if me.Can(PermEveryone) {
		set["notify_all"] = r.FormValue("notify_all")
	}
	for k, v := range set {
		if err := setUserSetting(ctx, s.DB, me.ID, k, v); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.Hub.NotifyUI()
	http.Redirect(w, r, "/account?flash=Saved", http.StatusSeeOther)
}

// rename gives a user another username. Nothing else depends on it: sessions,
// devices and tokens keep working. problem says why not.
func (s *Server) rename(r *http.Request, u *User, name string) (problem string, err error) {
	ctx := r.Context()
	name = strings.ToLower(strings.TrimSpace(name))
	if !usernameRE.MatchString(name) {
		return strings.ToUpper(usernameRule[:1]) + usernameRule[1:] + ".", nil
	}
	if name == u.Username {
		return "", nil
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE OR IGNORE users SET username = ? WHERE id = ?`, name, u.ID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "There is already a user named " + name + ".", nil
	}
	s.audit(r, viewer(ctx).ID, "user.rename", name, "was "+u.Username)
	s.Changed()
	return "", nil
}

// changeUsername renames the viewer, who proves it's them.
func (s *Server) changeUsername(w http.ResponseWriter, r *http.Request) {
	me := viewer(r.Context())
	pw := r.FormValue("current")
	u, wait, err := s.checkLogin(r, me.Username, pw)
	problem := ""
	name := strings.ToLower(strings.TrimSpace(r.FormValue("new_username")))
	switch {
	case err != nil:
	case wait > 0:
		problem = "Too many attempts. Wait a few minutes."
	case u == nil:
		problem = "Your current password is wrong. Nothing was changed."
	case len(name) > 1 && strings.Contains(strings.ToLower(pw), name):
		problem = "Your password contains that username. Change the password first."
	default:
		problem, err = s.rename(r, me, name)
	}
	switch {
	case err != nil:
		s.fail(w, err)
	case problem != "":
		s.renderAccount(w, r, accountData{Error: problem})
	default:
		http.Redirect(w, r, "/account?flash="+url.QueryEscape("You sign in as "+name+" from now on."), http.StatusSeeOther)
	}
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	u, wait, err := s.checkLogin(r, me.Username, r.FormValue("current"))
	problem := ""
	pw := r.FormValue("password")
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case wait > 0:
		problem = "Too many attempts. Wait a few minutes."
	case u == nil:
		problem = "That isn't your current password."
	case pw != r.FormValue("again"):
		problem = "The two new passwords don't match."
	case pw == r.FormValue("current"):
		problem = "That is the password you already have."
	default:
		problem = passwordProblem(me, pw)
	}
	if problem != "" {
		s.renderAccount(w, r, accountData{Error: problem})
		return
	}
	if err := setPassword(ctx, s.DB, me.ID, hashPassword(pw), false); err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, me.ID, "password.set", me.Username, "on the account page")
	if err := s.newSession(ctx, w, r, me.ID); err != nil { // this browser stays signed in
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/account?flash="+url.QueryEscape("Password changed. Other browsers were signed out."), http.StatusSeeOther)
}

func (s *Server) endOtherSessions(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`,
		viewer(r.Context()).ID, sessionHash(r)); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/account?flash=Signed+out+everywhere+else", http.StatusSeeOther)
}
