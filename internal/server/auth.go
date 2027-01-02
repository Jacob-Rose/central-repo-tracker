package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const sessionCookie = "stray_session"

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// enrollCode is short and easy to type: 8 base32 chars, shown as XXXX-XXXX.
func enrollCode() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	s := base32.StdEncoding.EncodeToString(b)
	return s[:4] + "-" + s[4:8]
}

func normalizeCode(c string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(c), "-", ""))
}

func hashToken(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

type ctxKey int

const deviceKey ctxKey = 1

// deviceAuth resolves the bearer token to a non-revoked device whose owner
// isn't disabled.
func (s *Server) deviceAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			httpError(w, http.StatusUnauthorized, "missing device token")
			return
		}
		var id string
		err := s.DB.QueryRowContext(r.Context(),
			`SELECT d.id FROM devices d LEFT JOIN users u ON u.id = d.user_id
			WHERE d.token_hash = ? AND d.revoked_at IS NULL AND u.disabled_at IS NULL`, hashToken(tok)).Scan(&id)
		if err != nil {
			httpError(w, http.StatusUnauthorized, "unknown or revoked device")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), deviceKey, id)))
	}
}

func deviceID(r *http.Request) string { id, _ := r.Context().Value(deviceKey).(string); return id }

// --- sessions ---

const sessionFor = 30 * 24 * time.Hour

// newSession signs the user in: call it only after checking their password.
func (s *Server) newSession(ctx context.Context, w http.ResponseWriter, r *http.Request, uid int64) error {
	tok := randomToken(32)
	now := time.Now()
	exp := now.Add(sessionFor)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO sessions (token_hash, expires_at, user_id, auth_at, created_at, ip) VALUES (?, ?, ?, ?, ?, ?)`,
		hashToken(tok), exp.Unix(), uid, now.Unix(), now.Unix(), clientIP(r)); err != nil {
		return err
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, now.Unix())
	_, _ = s.DB.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, now.Unix(), uid)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	return nil
}

// sessionHash identifies the request's session in the database ("" = none).
func sessionHash(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	return hashToken(c.Value)
}

// sessionUser is the signed-in user, or nil.
func (s *Server) sessionUser(r *http.Request) *User {
	h := sessionHash(r)
	if h == "" {
		return nil
	}
	u, err := scanUser(s.DB.QueryRowContext(r.Context(), `SELECT `+userCols+` FROM sessions se JOIN users u ON u.id = se.user_id
		WHERE se.token_hash = ? AND se.expires_at > ? AND u.disabled_at IS NULL`, h, time.Now().Unix()))
	if err != nil {
		return nil
	}
	return u
}

// mustSetUpFirst sends a user with a temporary password to choose their own
// before anything else, and then one without two-factor sign-in to set it up
// if the server requires it. It reports whether it answered the request.
func (s *Server) mustSetUpFirst(w http.ResponseWriter, r *http.Request, u *User) bool {
	to, why := "", ""
	switch {
	case u.MustChange:
		if r.URL.Path == "/account" || r.URL.Path == "/account/password" {
			return false
		}
		to, why = "/account", "choose a new password first"
	case !u.TwoFactor && s.twoFactorRequired(r.Context()):
		if r.URL.Path == twoFactorPath || strings.HasPrefix(r.URL.Path, twoFactorPath+"/") {
			return false
		}
		to, why = twoFactorPath, "set up two-factor sign-in first"
	default:
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || r.Header.Get("Accept") == "text/event-stream" {
		httpError(w, http.StatusForbidden, why)
	} else {
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
	return true
}

// requireLogin admits a signed-in user and puts them in the context (viewer).
func (s *Server) requireLogin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.sessionUser(r)
		if u == nil {
			if r.Header.Get("Accept") == "text/event-stream" {
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login?next="+urlQueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		// Same-site POSTs only: SameSite=Strict cookies already block cross-site
		// form posts; also reject an explicit foreign Origin.
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" && !sameOrigin(o, r) {
				httpError(w, http.StatusForbidden, "cross-origin request")
				return
			}
		}
		if s.mustSetUpFirst(w, r, u) {
			return
		}
		next(w, r.WithContext(viewAs(r, u)))
	}
}

// allow answers 404 to users without the permission, so the pages behind it
// don't show that they exist. It goes inside requireLogin or requireRead.
func allow(p Permission, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !viewer(r.Context()).Can(p) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				httpError(w, http.StatusNotFound, "not found")
			} else {
				http.NotFound(w, r)
			}
			return
		}
		next(w, r)
	}
}

// require is requireLogin for users with a permission, never an API token.
func (s *Server) require(p Permission, next http.HandlerFunc) http.HandlerFunc {
	in := s.requireLogin(allow(p, next))
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := bearer(r); ok {
			http.NotFound(w, r)
			return
		}
		in(w, r)
	}
}

func sameOrigin(origin string, r *http.Request) bool {
	o := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
	return o == r.Host || o == r.Header.Get("X-Forwarded-Host")
}
