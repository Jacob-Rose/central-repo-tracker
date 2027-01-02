package server

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Read-only API tokens, owned by a user and seeing what that user sees: "stray_r_" + 64 hex chars, stored as hashToken(token).
// A token can GET (or HEAD) everything the UI shows plus /api/v1/*; it can
// never reach a POST route (refuseBearerWrites, and those routes only take a
// session). See docs/debug-access.md.

const readTokenPrefix = "stray_r_"

func looksLikeReadToken(tok string) bool {
	return strings.HasPrefix(tok, readTokenPrefix) || strings.HasPrefix(tok, oldReadTokenPrefix)
}

const readTokenKey ctxKey = 2

// secretSettings are never shown to a read token or exported.
var secretSettings = map[string]bool{"webhook_secret": true, "ci_token": true, "ntfy_url": true}

// readTokenID is the API token behind this request (0: a session or none).
func readTokenID(r *http.Request) int64 { id, _ := r.Context().Value(readTokenKey).(int64); return id }

func isReadToken(r *http.Request) bool { return readTokenID(r) != 0 }

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	tok, _ := strings.CutPrefix(h, "Bearer ")
	return strings.TrimSpace(tok), true
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// refuseBearerWrites answers 403 to any non-GET/HEAD request carrying a read
// token, whatever the route, before routing.
func refuseBearerWrites(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok, ok := bearer(r); ok && looksLikeReadToken(tok) && !safeMethod(r.Method) {
			httpError(w, http.StatusForbidden, "read-only token")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// lookupReadToken checks the token on every request (no caching), by hash.
// The request then sees what the token's owner sees.
func (s *Server) lookupReadToken(ctx context.Context, tok string) (int64, *User) {
	if !looksLikeReadToken(tok) {
		return 0, nil
	}
	var id int64
	u, err := scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+`, t.id FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND t.scope = 'read' AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > ?)
			AND u.disabled_at IS NULL`,
		hashToken(tok), time.Now().Unix()), &id)
	if err != nil {
		return 0, nil
	}
	return id, u
}

// requireRead admits a session (like requireLogin) or a valid read token on
// GET/HEAD. A bad token, or no auth on /api/*, gets 401 JSON.
func (s *Server) requireRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if tok, ok := bearer(r); ok {
			if !safeMethod(r.Method) {
				httpError(w, http.StatusForbidden, "read-only token")
				return
			}
			id, u := s.lookupReadToken(r.Context(), tok)
			if u == nil {
				httpError(w, http.StatusUnauthorized, "unknown, expired or revoked token")
				return
			}
			s.touchToken(r, id)
			next(w, r.WithContext(context.WithValue(withViewer(r.Context(), u), readTokenKey, id)))
			return
		}
		if u := s.sessionUser(r); u != nil {
			if !s.mustSetUpFirst(w, r, u) {
				next(w, r.WithContext(viewAs(r, u)))
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			httpError(w, http.StatusUnauthorized, "login or read token required")
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login?next="+urlQueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
	}
}

// touchToken logs the use and records it, at most once a minute per token.
func (s *Server) touchToken(r *http.Request, id int64) {
	s.Log.Info("api token used", "token_id", id, "method", r.Method, "path", r.URL.Path)
	now := time.Now()
	s.tokenMu.Lock()
	last := s.tokenSeen[id]
	due := now.Sub(last) >= time.Minute
	if due {
		s.tokenSeen[id] = now
	}
	s.tokenMu.Unlock()
	if !due {
		return
	}
	_, _ = s.DB.ExecContext(r.Context(), `UPDATE api_tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ?`, now.Unix(), clientIP(r), id)
}

// --- account page: create, list, revoke ---

type APIToken struct {
	ID         int64
	Name       string
	CreatedAt  int64
	ExpiresAt  int64 // 0 = never
	LastUsedAt int64
	LastUsedIP string
	RevokedAt  int64
}

func (t APIToken) Expired() bool { return t.ExpiresAt != 0 && t.ExpiresAt <= time.Now().Unix() }

func (s *Server) apiTokens(ctx context.Context, uid int64) ([]APIToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, created_at, COALESCE(expires_at, 0), last_used_at, last_used_ip,
		COALESCE(revoked_at, 0) FROM api_tokens WHERE user_id = ? ORDER BY revoked_at IS NOT NULL, created_at DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.LastUsedIP, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

var tokenExpiries = map[string]time.Duration{"1": 24 * time.Hour, "7": 7 * 24 * time.Hour, "30": 30 * 24 * time.Hour, "never": 0}

func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "read-only token"
	}
	if len(name) > 100 {
		name = name[:100]
	}
	d, ok := tokenExpiries[r.FormValue("expires")]
	if !ok {
		d = tokenExpiries["30"]
	}
	now := time.Now()
	var exp any
	if d > 0 {
		exp = now.Add(d).Unix()
	}
	tok := readTokenPrefix + randomToken(32)
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO api_tokens (name, token_hash, scope, created_at, expires_at, user_id)
		VALUES (?, ?, 'read', ?, ?, ?)`, name, hashToken(tok), now.Unix(), exp, viewer(r.Context()).ID); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("api token created", "name", name)
	// Shown once, in this response; never put in a URL.
	s.renderAccount(w, r, accountData{NewToken: tok})
}

func (s *Server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL AND user_id = ?`,
		time.Now().Unix(), r.PathValue("id"), viewer(r.Context()).ID); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("api token revoked", "token_id", r.PathValue("id"))
	http.Redirect(w, r, "/account?flash=Token+revoked#tokens", http.StatusSeeOther)
}
