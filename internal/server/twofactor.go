package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Two-factor sign-in: after the password, a code from an authenticator app,
// or one of the recovery codes given when it was turned on. Each user turns
// it on for themselves; the require_two_factor setting makes everyone do so.

const (
	stepCookie    = "rt_login"       // names the sign-in waiting for its code
	stepFor       = 10 * time.Minute // how long it waits
	recoveryCodes = 10
	twoFactorPath = "/account/two-factor"
)

// --- signing in ---

// signIn finishes a sign-in whose password (or one-time link) was right:
// with a session, or by asking for the code first.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, u *User, next string) {
	ctx := r.Context()
	if !u.TwoFactor {
		if err := s.newSession(ctx, w, r, u.ID); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	tok, now := randomToken(32), time.Now()
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM login_steps WHERE expires_at < ?`, now.Unix())
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO login_steps (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		hashToken(tok), u.ID, now.Add(stepFor).Unix()); err != nil {
		s.fail(w, err)
		return
	}
	setStepCookie(w, r, tok, int(stepFor.Seconds()))
	http.Redirect(w, r, "/login/code?next="+urlQueryEscape(next), http.StatusSeeOther)
}

func setStepCookie(w http.ResponseWriter, r *http.Request, v string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: stepCookie, Value: v, Path: "/login", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

// stepUser is the user whose sign-in waits for a code in this browser, or nil.
func (s *Server) stepUser(r *http.Request) (*User, string, error) {
	c, err := r.Cookie(stepCookie)
	if err != nil || c.Value == "" {
		return nil, "", nil
	}
	h := hashToken(c.Value)
	u, err := scanUser(s.DB.QueryRowContext(r.Context(), `SELECT `+userCols+` FROM login_steps l JOIN users u ON u.id = l.user_id
		WHERE l.token_hash = ? AND l.expires_at > ? AND u.disabled_at IS NULL`, h, time.Now().Unix()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	return u, h, err
}

func (s *Server) codePage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	u, _, err := s.stepUser(r)
	switch {
	case err != nil:
		s.fail(w, err)
	case u == nil:
		http.Redirect(w, r, "/login?next="+urlQueryEscape(next), http.StatusSeeOther)
	default:
		s.renderCode(w, r, next, "")
	}
}

func (s *Server) renderCode(w http.ResponseWriter, r *http.Request, next, problem string) {
	s.render(w, r, "code", "Enter your code", map[string]string{"Next": next, "Error": problem})
}

func (s *Server) codeSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	next := safeNext(r.FormValue("next"))
	u, step, err := s.stepUser(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if u == nil { // took too long, or the password was changed meanwhile
		s.renderLogin(w, r, next, "", "That took too long. Sign in again.")
		return
	}
	ok, recovery, wait, err := s.checkCode(r, u, r.FormValue("code"))
	switch {
	case err != nil:
		s.fail(w, err)
		return
	case wait > 0:
		s.renderCode(w, r, next, fmt.Sprintf("Too many attempts. Try again in %s.", wait.Round(time.Second)+time.Second))
		return
	case !ok:
		time.Sleep(500 * time.Millisecond)
		s.renderCode(w, r, next, "That code isn't right, or was already used.")
		return
	}
	// Using the step up is what decides between two submissions of it.
	res, err := s.DB.ExecContext(ctx, `DELETE FROM login_steps WHERE token_hash = ?`, step)
	if err != nil {
		s.fail(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	setStepCookie(w, r, "", -1)
	if err := s.newSession(ctx, w, r, u.ID); err != nil {
		s.fail(w, err)
		return
	}
	if recovery {
		s.audit(r, u.ID, "login.recovery", u.Username, "with a recovery code")
		next = twoFactorPath + "?flash=" + url.QueryEscape("You used a recovery code; it won't work again. If you lost your app, set it up again here.")
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// checkCode takes a code from the app, or a recovery code, and uses it up.
// Wrong ones are limited per user, wherever they come from: only someone who
// has the password gets this far, and six digits can be guessed.
func (s *Server) checkCode(r *http.Request, u *User, code string) (ok, recovery bool, wait time.Duration, err error) {
	ctx := r.Context()
	code = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(code))
	key := "code\x00" + itoa(u.ID)
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if d := s.logins.wait(key); d > 0 {
		return false, false, d, nil
	}
	if len(code) == totpDigits {
		ok, err = s.useTOTP(ctx, u.ID, code)
	} else if code != "" {
		recovery = true
		ok, err = changed(s.DB.ExecContext(ctx, `UPDATE user_recovery_codes SET used_at = ? WHERE user_id = ? AND code_hash = ? AND used_at IS NULL`,
			time.Now().Unix(), u.ID, hashToken(code)))
	}
	if err != nil {
		return false, false, 0, err
	}
	if !ok {
		s.logins.fail(key, freePerUser)
		s.audit(r, 0, "login.fail", u.Username, "wrong two-factor code")
		return false, false, 0, nil
	}
	s.logins.clear(key)
	return true, recovery, 0, nil
}

func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// useTOTP checks a code of the user's app. Each works once.
func (s *Server) useTOTP(ctx context.Context, uid int64, code string) (bool, error) {
	secret, err := s.totpSecret(ctx, uid)
	if err != nil || secret == "" {
		return false, err
	}
	step := matchTOTP(secret, code, time.Now())
	if step == 0 {
		return false, nil
	}
	return changed(s.DB.ExecContext(ctx, `UPDATE user_totp SET last_step = ? WHERE user_id = ? AND last_step < ?`, step, uid, step))
}

// totpSecret is "" if the user has none. One that can't be decrypted (the
// server's key was replaced) counts as none: recovery codes still work.
func (s *Server) totpSecret(ctx context.Context, uid int64) (string, error) {
	var enc []byte
	err := s.DB.QueryRowContext(ctx, `SELECT secret_enc FROM user_totp WHERE user_id = ?`, uid).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	secret, err := s.openFor(sealTOTP, enc)
	if err != nil {
		s.Log.Error("two-factor secret", "user", uid, "err", err)
		return "", nil
	}
	return secret, nil
}

// --- the account page's part ---

func (s *Server) twoFactorRequired(ctx context.Context) bool {
	return s.setting(ctx, "require_two_factor") == "1"
}

type twoFactorData struct {
	Required bool
	Left     int // unused recovery codes
	Error    string
	// Setting it up: shown until a first code is entered.
	QR     template.URL
	Secret string
	Codes  []string // new recovery codes, shown once
}

func (s *Server) renderTwoFactor(w http.ResponseWriter, r *http.Request, d twoFactorData) {
	ctx := r.Context()
	d.Required = s.twoFactorRequired(ctx)
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_recovery_codes WHERE user_id = ? AND used_at IS NULL`,
		viewer(ctx).ID).Scan(&d.Left); err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "twofactor", "Two-factor sign-in", d)
}

func (s *Server) twoFactorPage(w http.ResponseWriter, r *http.Request) {
	s.renderTwoFactor(w, r, twoFactorData{})
}

// passwordAgain checks the viewer's password before a change to how they
// sign in, so that a browser left open isn't enough for one. It answers the
// request if the password is wrong.
func (s *Server) passwordAgain(w http.ResponseWriter, r *http.Request) bool {
	u, wait, err := s.checkLogin(r, viewer(r.Context()).Username, r.FormValue("current"))
	switch {
	case err != nil:
		s.fail(w, err)
	case wait > 0:
		s.renderTwoFactor(w, r, twoFactorData{Error: "Too many attempts. Wait a few minutes."})
	case u == nil:
		s.renderTwoFactor(w, r, twoFactorData{Error: "That isn't your password. Nothing was changed."})
	default:
		return true
	}
	return false
}

// startTwoFactor makes a secret and shows it. Nothing changes about signing
// in until a code made from it is entered.
func (s *Server) startTwoFactor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	if me.TwoFactor {
		http.Redirect(w, r, twoFactorPath, http.StatusSeeOther)
		return
	}
	if !s.passwordAgain(w, r) {
		return
	}
	secret := newTOTPSecret()
	enc, err := s.sealFor(sealTOTP, secret)
	if err == nil {
		_, err = s.DB.ExecContext(ctx, `INSERT INTO user_totp (user_id, secret_enc) VALUES (?, ?)
			ON CONFLICT(user_id) DO UPDATE SET secret_enc = excluded.secret_enc, last_step = 0 WHERE enabled_at = 0`, me.ID, enc)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.showSecret(w, r, secret, "")
}

func (s *Server) showSecret(w http.ResponseWriter, r *http.Request, secret, problem string) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h // some apps split the label at every colon
	}
	img, err := qrImage(totpURI(secret, viewer(r.Context()).Username, host))
	if err != nil {
		s.fail(w, err)
		return
	}
	s.renderTwoFactor(w, r, twoFactorData{QR: img, Secret: spaced(secret), Error: problem})
}

// confirmTwoFactor turns it on, once a code shows that the app has the
// secret, and signs the user's other browsers out.
func (s *Server) confirmTwoFactor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	secret, err := s.totpSecret(ctx, me.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if me.TwoFactor || secret == "" {
		http.Redirect(w, r, twoFactorPath, http.StatusSeeOther)
		return
	}
	step := matchTOTP(secret, strings.ReplaceAll(strings.TrimSpace(r.FormValue("code")), " ", ""), time.Now())
	if step == 0 {
		s.showSecret(w, r, secret, "That code isn't right. Codes change every 30 seconds; if it keeps failing, check that your phone's clock is set automatically.")
		return
	}
	var codes []string
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if on, err := changed(tx.ExecContext(ctx, `UPDATE user_totp SET enabled_at = ?, last_step = ? WHERE user_id = ? AND enabled_at = 0`,
			time.Now().Unix(), step, me.ID)); err != nil || !on {
			return errors.Join(err, errIf(!on, "two-factor sign-in was already on"))
		}
		if codes, err = newRecoveryCodes(ctx, tx, me.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, me.ID, sessionHash(r))
		return err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, me.ID, "two-factor.on", me.Username, "")
	me.TwoFactor = true
	s.renderTwoFactor(w, r, twoFactorData{Codes: codes})
}

func errIf(cond bool, msg string) error {
	if cond {
		return errors.New(msg)
	}
	return nil
}

func (s *Server) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// newRecoveryCodes replaces the user's recovery codes. 50 random bits each.
func newRecoveryCodes(ctx context.Context, q execQuerier, uid int64) ([]string, error) {
	if _, err := q.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, uid); err != nil {
		return nil, err
	}
	var out []string
	for range recoveryCodes {
		b := make([]byte, 7)
		_, _ = rand.Read(b)
		c := b32.EncodeToString(b)[:10]
		if _, err := q.ExecContext(ctx, `INSERT INTO user_recovery_codes (user_id, code_hash) VALUES (?, ?)`, uid, hashToken(c)); err != nil {
			return nil, err
		}
		out = append(out, c[:5]+"-"+c[5:])
	}
	return out, nil
}

func (s *Server) renewRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	if !me.TwoFactor {
		http.Redirect(w, r, twoFactorPath, http.StatusSeeOther)
		return
	}
	if !s.passwordAgain(w, r) {
		return
	}
	var codes []string
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		codes, err = newRecoveryCodes(ctx, tx, me.ID)
		return err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, me.ID, "two-factor.codes", me.Username, "new recovery codes")
	s.renderTwoFactor(w, r, twoFactorData{Codes: codes})
}

// stopTwoFactor turns it off, also where it is required: that is how someone
// moves to another phone. They then have to set it up again at once.
func (s *Server) stopTwoFactor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	if !s.passwordAgain(w, r) {
		return
	}
	if err := s.inTx(ctx, func(tx *sql.Tx) error { return removeTwoFactor(ctx, tx, me.ID) }); err != nil {
		s.fail(w, err)
		return
	}
	s.audit(r, me.ID, "two-factor.off", me.Username, "")
	http.Redirect(w, r, twoFactorPath+"?flash="+url.QueryEscape("Two-factor sign-in is off."), http.StatusSeeOther)
}

func removeTwoFactor(ctx context.Context, q execQuerier, uid int64) error {
	for _, t := range []string{"user_totp", "user_recovery_codes", "login_steps"} {
		if _, err := q.ExecContext(ctx, `DELETE FROM `+t+` WHERE user_id = ?`, uid); err != nil {
			return err
		}
	}
	return nil
}

// resetTwoFactor turns it off for someone who lost their app and recovery
// codes, and signs them out.
func (s *Server) resetTwoFactor(w http.ResponseWriter, r *http.Request) {
	u := s.changeUser(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := removeTwoFactor(ctx, tx, u.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID)
		return err
	})
	if err == nil {
		s.audit(r, viewer(ctx).ID, "two-factor.reset", u.Username, "")
	}
	s.finish(w, r, u, err, userPath(u), u.Label()+" signs in with only their password now, and was signed out.")
}
