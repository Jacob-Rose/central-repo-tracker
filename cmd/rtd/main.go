// rtd is the repo-tracker server.
//
// Configuration (environment):
//
//	RT_DATA            data directory (default ./data; /data in the container)
//	RT_LISTEN          listen address (default :8080)
//	RT_ADMIN_PASSWORD  web UI password (if unset, one is generated and logged)
//	RT_SECRET_KEY      key for encrypting forge tokens (if unset, generated
//	                   into $RT_DATA/secret.key)
//	RT_TAILSCALE_SOCKET tailscaled's LocalAPI socket, to put the tailnet name
//	                   in enroll commands (default
//	                   /var/run/tailscale/tailscaled.sock; unused if absent)
//	RT_HOST_PORT       port published on the host, for that address
//	RT_OFFLINE         1: no forge API calls, notifications or backups (for
//	                   replaying a sanitized copy locally; docs/debug-access.md)
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/server"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version":
			fmt.Println("rtd", version.String())
			return
		case "healthcheck": // for container HEALTHCHECK (no curl in the image)
			addr := env("RT_LISTEN", ":8080")
			if strings.HasPrefix(addr, ":") {
				addr = "127.0.0.1" + addr
			}
			c := &http.Client{Timeout: 4 * time.Second}
			resp, err := c.Get("http://" + addr + "/healthz")
			if err != nil || resp.StatusCode != 200 {
				os.Exit(1)
			}
			return
		}
	}
	// Logs go to stdout and to an in-memory ring for GET /api/v1/logs.
	ring := server.NewLogRing(server.LogRingSize)
	log := slog.New(server.NewTeeHandler(slog.NewTextHandler(os.Stdout, nil), ring))
	if err := run(log, ring); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func run(log *slog.Logger, ring *server.LogRing) error {
	dataDir := env("RT_DATA", "data")
	listen := env("RT_LISTEN", ":8080")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := server.OpenDB(dataDir)
	if err != nil {
		return err
	}
	defer db.Close()
	applied, err := server.Migrate(ctx, db)
	if err != nil {
		return err
	}
	if len(applied) > 0 {
		log.Info("migrations applied", "files", applied)
	}

	envKeys, err := server.SettingsFromEnv(ctx, db, os.Getenv)
	if err != nil {
		return err
	} else if len(envKeys) > 0 {
		log.Info("settings from environment", "keys", envKeys)
	}
	pw := os.Getenv("RT_ADMIN_PASSWORD")
	if pw == "" {
		pw, err = generatedPassword(dataDir)
		if err != nil {
			return err
		}
		ring.Redact(pw) // stdout keeps it; the logs API must not
		log.Warn("RT_ADMIN_PASSWORD not set; using generated password from " + filepath.Join(dataDir, "admin-password") + ": " + pw)
	}
	key, err := secretKey(dataDir)
	if err != nil {
		return err
	}

	ring.Redact(pw)
	offline := os.Getenv("RT_OFFLINE") == "1"
	if offline {
		log.Info("offline mode: no forge calls, notifications or backups")
	}
	s := &server.Server{DB: db, Log: log, AdminPassword: pw, SecretKey: key, DataDir: dataDir,
		TailscaleSocket: env("RT_TAILSCALE_SOCKET", server.DefaultTailscaleSocket), HostPort: os.Getenv("RT_HOST_PORT"),
		Logs: ring, Offline: offline, EnvSettings: envKeys, StartedAt: time.Now()}
	srv := &http.Server{
		Addr:              listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// Shutdown waits for active connections; the UI event stream never ends
	// on its own, so close it or every stop runs into the timeout below.
	srv.RegisterOnShutdown(s.Stop)
	go s.Run(ctx)

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", listen, "data", dataDir, "version", version.Version)

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// Under Docker's 10s grace period before SIGKILL.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func readOrCreate(path string, gen func() string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), nil
	}
	v := gen()
	if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
		return "", err
	}
	return v, nil
}

func generatedPassword(dataDir string) (string, error) {
	return readOrCreate(filepath.Join(dataDir, "admin-password"), func() string {
		b := make([]byte, 12)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)
	})
}

func secretKey(dataDir string) ([]byte, error) {
	v := os.Getenv("RT_SECRET_KEY")
	if v == "" {
		var err error
		v, err = readOrCreate(filepath.Join(dataDir, "secret.key"), func() string {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			return hex.EncodeToString(b)
		})
		if err != nil {
			return nil, err
		}
	}
	return []byte(v), nil
}
