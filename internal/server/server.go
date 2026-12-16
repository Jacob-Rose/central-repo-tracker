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
	"net/url"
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
	DataDir       string // for daily backups (optional)
	DB            *sql.DB
	Log           *slog.Logger
	Hub           *Hub
	AdminPassword string
	SecretKey     []byte // encrypts forge tokens at rest
	// TailscaleSocket is tailscaled's LocalAPI socket, used to show the
	// tailnet name in the enroll command ("" or missing: not used).
	TailscaleSocket string
	// HostPort is the port published on the host, for that address.
	HostPort string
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

	tokenMu   sync.Mutex
	tokenSeen map[int64]time.Time // last last_used_at write per API token

	stopping chan struct{} // closed by Stop: ends long-lived streams
	stopOnce sync.Once
}

// Stop ends long-lived responses (the UI event stream) so http.Server's
// Shutdown, which waits for active connections, finishes at once instead of
// running out its timeout. Register it with http.Server.RegisterOnShutdown.
func (s *Server) Stop() {
	s.init()
	s.stopOnce.Do(func() { close(s.stopping) })
}

func (s *Server) init() {
	s.initOnce.Do(func() {
		if s.Hub == nil {
			s.Hub = NewHub()
		}
		s.kick = make(chan struct{}, 1)
		s.stopping = make(chan struct{})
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
	mux.HandleFunc("POST /logout", s.logout)
	// GET pages also take a read-only API token (requireRead). GET handlers
	// must never change state: TestReadTokenGETsChangeNothing checks.
	mux.HandleFunc("GET /ui/events", s.requireRead(s.uiEvents))
	mux.HandleFunc("GET /{$}", s.requireRead(s.dashboard))
	mux.HandleFunc("GET /repos/{repo}", s.requireRead(s.repoPage))
	mux.HandleFunc("GET /repos/{repo}/graph", s.requireRead(s.repoGraphPart))
	mux.HandleFunc("POST /repos/{repo}/rename", s.requireLogin(s.renameRepo))
	mux.HandleFunc("POST /repos/{repo}/archive", s.requireLogin(s.archiveRepo))
	mux.HandleFunc("GET /devices", s.requireRead(s.devicesPage))
	mux.HandleFunc("POST /devices/enroll-code", s.requireLogin(s.newEnrollCode))
	mux.HandleFunc("POST /devices/{id}/revoke", s.requireLogin(s.revokeDevice))
	mux.HandleFunc("POST /devices/{id}/rename", s.requireLogin(s.renameDevice))
	mux.HandleFunc("POST /devices/{id}/rescan", s.requireLogin(s.rescanDevice))
	mux.HandleFunc("GET /agents", s.requireRead(s.agentsPage))
	mux.HandleFunc("GET /attention", s.requireRead(s.attentionPage))
	mux.HandleFunc("POST /attention/{id}/dismiss", s.requireLogin(s.dismissAttention))
	mux.HandleFunc("GET /forges", s.requireRead(s.forgesPage))
	mux.HandleFunc("POST /forges", s.requireLogin(s.addForge))
	mux.HandleFunc("POST /forges/{id}/delete", s.requireLogin(s.deleteForge))
	mux.HandleFunc("POST /forges/{id}/sync", s.requireLogin(s.syncForgeNow))
	mux.HandleFunc("POST /forges/{id}/owners", s.requireLogin(s.setForgeOwners))
	mux.HandleFunc("POST /forges/{id}/aliases", s.requireLogin(s.addAlias))
	mux.HandleFunc("POST /forges/{id}/aliases/delete", s.requireLogin(s.deleteAlias))
	mux.HandleFunc("POST /forges/{id}/aliases/reject", s.requireLogin(s.rejectAlias))
	mux.HandleFunc("GET /settings", s.requireRead(s.settingsPage))
	mux.HandleFunc("POST /settings", s.requireLogin(s.saveSettings))
	mux.HandleFunc("POST /settings/tokens", s.requireLogin(s.createAPIToken))
	mux.HandleFunc("POST /settings/tokens/{id}/revoke", s.requireLogin(s.revokeAPIToken))

	// Read-only debug API (session or read token). See docs/debug-access.md.
	mux.HandleFunc("GET /api/v1/status", s.requireRead(s.apiStatus))
	mux.HandleFunc("GET /api/v1/export", s.requireRead(s.apiExport))
	mux.HandleFunc("GET /api/v1/export/db", s.requireRead(s.apiExportDB))
	mux.HandleFunc("GET /api/v1/repos/{id}/explain", s.requireRead(s.apiExplain))
	mux.HandleFunc("GET /api/v1/logs", s.requireRead(s.apiLogs))

	return logRequests(s.Log, securityHeaders(refuseBearerWrites(mux)))
}

// Run starts background jobs; returns when ctx ends.
func (s *Server) Run(ctx context.Context) {
	s.init()
	s.background(ctx)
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
		log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code, "dur_ms", time.Since(start).Milliseconds())
	})
}

func urlQueryEscape(s string) string { return url.QueryEscape(s) }
