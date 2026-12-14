package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const sessionCookie = "rt_session"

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

// deviceAuth resolves the bearer token to a non-revoked device.
func (s *Server) deviceAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			httpError(w, http.StatusUnauthorized, "missing device token")
			return
		}
		var id string
		err := s.DB.QueryRowContext(r.Context(),
			`SELECT id FROM devices WHERE token_hash = ? AND revoked_at IS NULL`, hashToken(tok)).Scan(&id)
		if err != nil {
			httpError(w, http.StatusUnauthorized, "unknown or revoked device")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), deviceKey, id)))
	}
}

func deviceID(r *http.Request) string { id, _ := r.Context().Value(deviceKey).(string); return id }

// --- admin sessions ---

func (s *Server) checkPassword(pw string) bool {
	a := sha256.Sum256([]byte(pw))
	b := sha256.Sum256([]byte(s.AdminPassword))
	return s.AdminPassword != "" && subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (s *Server) newSession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	tok := randomToken(32)
	exp := time.Now().Add(30 * 24 * time.Hour)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO sessions (token_hash, expires_at) VALUES (?, ?)`, hashToken(tok), exp.Unix()); err != nil {
		return err
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, time.Now().Unix())
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	return nil
}

func (s *Server) loggedIn(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	var n int
	_ = s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		hashToken(c.Value), time.Now().Unix()).Scan(&n)
	return n > 0
}

func (s *Server) requireLogin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.loggedIn(r) {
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
		next(w, r)
	}
}

func sameOrigin(origin string, r *http.Request) bool {
	o := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
	return o == r.Host || o == r.Header.Get("X-Forwarded-Host")
}
