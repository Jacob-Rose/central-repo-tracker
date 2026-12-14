// Package server is rtd: the central service agents report to.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"repotracker/internal/proto"
	"repotracker/internal/version"
)

//go:embed webui
var webuiFS embed.FS

type Server struct {
	DB  *pgxpool.Pool
	Log *slog.Logger
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"version": version.Version, "commit": version.Commit, "schema": proto.SchemaVersion,
		})
	})

	// Agent protocol: wired up in Phase 2 (see PLAN.md §7).
	for _, p := range []string{proto.PathEnroll, proto.PathIngest, proto.PathReconcile, proto.PathHeartbeat} {
		mux.HandleFunc("POST "+p, notImplemented)
	}
	mux.HandleFunc("GET "+proto.PathEvents, notImplemented)

	ui, _ := fs.Sub(webuiFS, "webui")
	mux.Handle("GET /", http.FileServerFS(ui))

	return logRequests(s.Log, mux)
}

// healthz reports 200 only when the database answers, so container
// orchestration restarts a server that has lost its DB.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.DB.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func notImplemented(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "not implemented yet"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code,
			"dur_ms", time.Since(start).Milliseconds())
	})
}
