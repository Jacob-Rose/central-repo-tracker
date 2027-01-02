// Package server is rtd: the central service agents report to.
package server

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

//go:embed static
var staticFS embed.FS

// StaleAfter: a device not heard from for this long is shown as stale.
var StaleAfter = 30 * time.Minute

type Server struct {
	DataDir   string // for daily backups (optional)
	DB        *sql.DB
	Log       *slog.Logger
	Hub       *Hub
	SecretKey []byte // encrypts forge tokens and two-factor secrets at rest
	// TailscaleSocket is tailscaled's LocalAPI socket, used to show the
	// tailnet name in the enroll command ("" or missing: not used).
	TailscaleSocket string
	// HostPort is the port published on the host, for that address.
	HostPort string
	// TrustedProxies are believed about who a request is from
	// (X-Forwarded-For), besides this machine itself. See clientaddr.go.
	TrustedProxies []netip.Prefix
	// Logs, if set, holds recent log records for GET /api/v1/logs.
	Logs *LogRing
	// Offline (RT_OFFLINE): no forge API calls, notifications or backups;
	// for replaying a copy of real data on a local build.
	Offline bool
	// EnvSettings are the setting keys pinned by RT_<KEY> variables.
	EnvSettings []string
	// StartedAt is when the server started (default: first Handler call).
	StartedAt time.Time

	kick    chan struct{}
	forgeMu sync.Mutex
	// historyMu serializes reading forge history for the commit graph.
	historyMu sync.Mutex
	pages     *pages
	initOnce  sync.Once
	tsOnce    sync.Once
	tsClient  *tailscale
	jobs      jobStats

	logins  throttle
	loginMu sync.Mutex // password checks run one at a time

	tokenMu   sync.Mutex
	tokenSeen map[int64]time.Time // last last_used_at write per API token

	life lifecycle // the shutdown event, and the jobs that hear it
}

// Stop tells everything long-running that the server is shutting down: event
// streams and long polls end (http.Server's Shutdown waits for those), and
// background jobs are cancelled. It returns at once; see Wait.
func (s *Server) Stop() { s.life.shutdown() }

// Wait returns once all background jobs have ended, so the database can be
// closed. If ctx ends first, the error names those still running. Call it
// after Stop, once requests are finished: they can start jobs.
func (s *Server) Wait(ctx context.Context) error { return s.life.wait(ctx) }

func (s *Server) init() {
	s.initOnce.Do(func() {
		if s.Hub == nil {
			s.Hub = NewHub()
		}
		s.kick = make(chan struct{}, 1)
		s.pages = mustParsePages()
		if s.StartedAt.IsZero() {
			s.StartedAt = time.Now()
		}
		s.tokenSeen = map[int64]time.Time{}
	})
}

// Changed signals that checkout or forge data changed: open UI pages refresh
// and background jobs (rules, compare) run soon.
func (s *Server) Changed() {
	s.Hub.NotifyUI()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Server) Handler() http.Handler {
	s.init()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("POST /hooks/{kind}", s.handleHook)
	// schema is the agent snapshot format; db_migration the newest database
	// migration applied (migrations run at startup, before the server listens).
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		var last string
		var n int
		_ = s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(MAX(name), ''), COUNT(*) FROM schema_migrations`).Scan(&last, &n)
		writeJSON(w, http.StatusOK, map[string]any{"version": version.Version, "commit": version.Commit,
			"schema": proto.SchemaVersion, "db_migration": last, "db_migrations": n})
	})

	// Agent protocol (bearer device token).
	mux.HandleFunc("POST "+proto.PathEnroll, s.handleEnroll)
	mux.HandleFunc("POST "+proto.PathIngest, s.deviceAuth(s.handleIngest))
	mux.HandleFunc("POST "+proto.PathReconcile, s.deviceAuth(s.handleReconcile))
	mux.HandleFunc("POST "+proto.PathHeartbeat, s.deviceAuth(s.handleHeartbeat))
	mux.HandleFunc("GET "+proto.PathEvents, s.deviceAuth(s.handleEvents))
	mux.HandleFunc("POST /v1/ci", s.handleCI)

	// Web UI (session cookie).
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(http.FileServerFS(static), time.Hour)))
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /login/code", s.codePage)
	mux.HandleFunc("POST /login/code", s.codeSubmit)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /setup/{token}", s.linkPage("setup"))
	mux.HandleFunc("POST /setup/{token}", s.linkSubmit("setup"))
	mux.HandleFunc("GET /reset/{token}", s.linkPage("reset"))
	mux.HandleFunc("POST /reset/{token}", s.linkSubmit("reset"))
	// GET pages also take a read-only API token (requireRead). GET handlers
	// must never change state: TestReadTokenGETsChangeNothing checks.
	mux.HandleFunc("GET /ui/events", s.requireRead(s.uiEvents))
	mux.HandleFunc("GET /{$}", s.requireRead(s.dashboard))
	mux.HandleFunc("GET /repos/{repo}", s.requireRead(s.repoPage))
	mux.HandleFunc("GET /repos/{repo}/graph", s.requireRead(s.repoGraphPart))
	mux.HandleFunc("GET /repos/{repo}/history", s.requireRead(s.repoHistoryPart))
	mux.HandleFunc("POST /repos/{repo}/rename", s.requireLogin(s.renameRepo))
	mux.HandleFunc("POST /repos/{repo}/archive", s.requireLogin(s.archiveRepo))
	mux.HandleFunc("POST /repos/{repo}/request", s.requireLogin(s.requestRepo))
	mux.HandleFunc("POST /repos/{repo}/sharing", s.requireLogin(s.saveRepoSharing))
	mux.HandleFunc("POST /view", s.requireLogin(s.setOrgView))
	mux.HandleFunc("GET /sharing", s.requireLogin(s.sharingPage))
	mux.HandleFunc("POST /sharing", s.requireLogin(s.saveSharing))
	mux.HandleFunc("GET /devices", s.requireRead(s.devicesPage))
	mux.HandleFunc("POST /devices/enroll-code", s.requireLogin(s.newEnrollCode))
	mux.HandleFunc("POST /devices/{id}/revoke", s.requireLogin(s.revokeDevice))
	mux.HandleFunc("POST /devices/{id}/rename", s.requireLogin(s.renameDevice))
	mux.HandleFunc("POST /devices/{id}/private", s.requireLogin(s.setDevicePrivate))
	mux.HandleFunc("POST /devices/{id}/rescan", s.requireLogin(s.rescanDevice))
	mux.HandleFunc("GET /pulls", s.requireRead(s.pullsPage))
	mux.HandleFunc("GET /issues", s.requireRead(s.issuesPage))
	mux.HandleFunc("GET /agents", s.requireRead(s.agentsPage))
	mux.HandleFunc("GET /attention", s.requireRead(s.attentionPage))
	mux.HandleFunc("POST /attention/{id}/dismiss", s.requireLogin(s.dismissAttention))
	mux.HandleFunc("GET /forges", s.requireRead(s.forgesPage))
	mux.HandleFunc("POST /forges", s.requireLogin(s.addForge))
	mux.HandleFunc("POST /forges/{id}/delete", s.requireLogin(s.deleteForge))
	mux.HandleFunc("POST /forges/{id}/sync", s.requireLogin(s.syncForgeNow))
	mux.HandleFunc("POST /forges/{id}/owners", s.requireLogin(s.setForgeOwners))
	mux.HandleFunc("POST /forges/{id}/aliases", s.require(PermForges, s.addAlias))
	mux.HandleFunc("POST /forges/{id}/aliases/delete", s.require(PermForges, s.deleteAlias))
	mux.HandleFunc("POST /forges/{id}/aliases/reject", s.require(PermForges, s.rejectAlias))
	mux.HandleFunc("GET /settings", s.requireRead(allow(PermServer, s.settingsPage)))
	mux.HandleFunc("POST /settings", s.require(PermServer, s.saveSettings))

	// Each user's own account.
	mux.HandleFunc("GET /account", s.requireLogin(s.accountPage))
	mux.HandleFunc("POST /account", s.requireLogin(s.saveAccount))
	mux.HandleFunc("POST /account/username", s.require(PermUsers, s.changeUsername))
	mux.HandleFunc("POST /account/password", s.requireLogin(s.changePassword))
	mux.HandleFunc("GET /account/two-factor", s.requireLogin(s.twoFactorPage))
	mux.HandleFunc("POST /account/two-factor/start", s.requireLogin(s.startTwoFactor))
	mux.HandleFunc("POST /account/two-factor/confirm", s.requireLogin(s.confirmTwoFactor))
	mux.HandleFunc("POST /account/two-factor/codes", s.requireLogin(s.renewRecoveryCodes))
	mux.HandleFunc("POST /account/two-factor/off", s.requireLogin(s.stopTwoFactor))
	mux.HandleFunc("POST /account/sessions/end", s.requireLogin(s.endOtherSessions))
	mux.HandleFunc("POST /account/tokens", s.requireLogin(s.createAPIToken))
	mux.HandleFunc("POST /account/tokens/{id}/revoke", s.requireLogin(s.revokeAPIToken))

	// Users, for admins. An API token can't open these.
	mux.HandleFunc("POST /admin/requests/{id}", s.require(PermRepos, s.answerRequest))
	mux.HandleFunc("POST /admin/users/{id}/username", s.require(PermUsers, s.renameUser))
	mux.HandleFunc("GET /admin", s.require(PermUsers, s.adminPage))
	mux.HandleFunc("GET /admin/confirm", s.require(PermUsers, s.confirmPage))
	mux.HandleFunc("POST /admin/confirm", s.require(PermUsers, s.confirmSubmit))
	mux.HandleFunc("POST /admin/users", s.require(PermUsers, s.createUser))
	mux.HandleFunc("GET /admin/users/{id}", s.require(PermUsers, s.userPage))
	mux.HandleFunc("POST /admin/users/{id}/reset", s.require(PermUsers, s.resetUser))
	mux.HandleFunc("POST /admin/users/{id}/two-factor/reset", s.require(PermUsers, s.resetTwoFactor))
	mux.HandleFunc("POST /admin/users/{id}/role", s.require(PermUsers, s.setUserRole))
	mux.HandleFunc("POST /admin/users/{id}/disable", s.require(PermUsers, s.disableUser))
	mux.HandleFunc("POST /admin/users/{id}/delete", s.require(PermUsers, s.deleteUser))
	mux.HandleFunc("POST /admin/users/{id}/sessions/end", s.require(PermUsers, s.endUserSessions))
	mux.HandleFunc("POST /admin/users/{id}/enroll-code", s.require(PermUsers, s.enrollCodeFor))
	mux.HandleFunc("POST /admin/devices/{id}/move", s.require(PermUsers, s.moveDevice))

	// Read-only JSON API (session or read token). See docs/debug-access.md.
	mux.HandleFunc("GET /api/v1/repos", s.requireRead(s.apiRepoList))
	mux.HandleFunc("GET /api/v1/repos/{id}", s.requireRead(s.apiRepoDetail))
	mux.HandleFunc("GET /api/v1/checkouts", s.requireRead(s.apiCheckoutList))
	mux.HandleFunc("GET /api/v1/attention", s.requireRead(s.apiAttentionList))
	mux.HandleFunc("GET /api/v1/activity", s.requireRead(s.apiActivity))
	// And for debugging the server itself.
	mux.HandleFunc("GET /api/v1/status", s.requireRead(s.apiStatus))
	mux.HandleFunc("GET /api/v1/export", s.requireRead(allow(PermServer, s.apiExport)))
	mux.HandleFunc("GET /api/v1/export/db", s.requireRead(allow(PermServer, s.apiExportDB)))
	mux.HandleFunc("GET /api/v1/repos/{id}/explain", s.requireRead(s.apiExplain))
	mux.HandleFunc("GET /api/v1/logs", s.requireRead(allow(PermServer, s.apiLogs)))

	return s.realAddr(logRequests(s.Log, securityHeaders(refuseBearerWrites(mux))))
}

// Start starts the background jobs. They run until Stop.
func (s *Server) Start() {
	s.init()
	s.life.run(context.Background(), "background", 0, s.background)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.DB.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func cacheFor(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age="+itoa(int64(d/time.Second)))
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:")
		h.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" || r.URL.Path == "/ui/events" || r.URL.Path == proto.PathEvents ||
			(rec.code < 400 && len(r.URL.Path) > 7 && r.URL.Path[:8] == "/static/") {
			return
		}
		log.Info("http", "method", r.Method, "path", loggedPath(r.URL.Path), "status", rec.code, "dur_ms", time.Since(start).Milliseconds())
	})
}

// loggedPath is a request path without the secret in one-time links.
func loggedPath(p string) string {
	for _, pre := range []string{"/setup/", "/reset/"} {
		if strings.HasPrefix(p, pre) {
			return pre + "…"
		}
	}
	return p
}

func urlQueryEscape(s string) string { return url.QueryEscape(s) }
