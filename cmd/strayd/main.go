// strayd is the Stray server.
//
// Configuration (environment):
//
//	STRAY_DATA            data directory (default ./data; /data in the container)
//	STRAY_LISTEN          listen address (default :8080)
//	STRAY_ADMIN_USER      username of the first admin (default "admin"), and
//	STRAY_ADMIN_PASSWORD  its first password (if unset, one is generated and
//	                   logged). Both are read only until it has a password.
//	                   Locked out later: strayd admin reset-password <username>
//	                   (or reset-two-factor, for a lost authenticator app)
//	STRAY_SECRET_KEY      key for encrypting stored secrets (if unset, generated
//	                   into $STRAY_DATA/secret.key)
//	STRAY_TAILSCALE_SOCKET tailscaled's LocalAPI socket, to put the tailnet name
//	                   in enroll commands (default
//	                   /var/run/tailscale/tailscaled.sock; unused if absent)
//	STRAY_HOST_PORT       port published on the host, for that address
//	STRAY_TRUSTED_PROXIES addresses or ranges, comma separated, of reverse proxies
//	                   whose X-Forwarded-For is believed. This machine and a
//	                   container's host always are.
//	STRAY_OFFLINE         1: no forge API calls, notifications or backups (for
//	                   replaying a sanitized copy locally; docs/debug-access.md)
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Jacob-Rose/stray/internal/oldenv"
	"github.com/Jacob-Rose/stray/internal/server"
	"github.com/Jacob-Rose/stray/internal/version"
)

func main() {
	oldenv.Adopt()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version":
			fmt.Println("strayd", version.String())
			return
		case "healthcheck": // for container HEALTHCHECK (no curl in the image)
			addr := env("STRAY_LISTEN", ":8080")
			if strings.HasPrefix(addr, ":") {
				addr = "127.0.0.1" + addr
			}
			c := &http.Client{Timeout: 4 * time.Second}
			resp, err := c.Get("http://" + addr + "/healthz")
			if err != nil || resp.StatusCode != 200 {
				os.Exit(1)
			}
			return
		case "admin": // strayd admin list-users | reset-password | reset-two-factor <username>
			if err := adminCommand(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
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

func adminCommand(args []string) error {
	ctx := context.Background()
	db, err := server.OpenDB(env("STRAY_DATA", "data"))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := server.Migrate(ctx, db); err != nil {
		return err
	}
	return server.AdminCommand(ctx, db, args, os.Stdout)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func run(log *slog.Logger, ring *server.LogRing) error {
	dataDir := env("STRAY_DATA", "data")
	listen := env("STRAY_LISTEN", ":8080")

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
	if err := firstPassword(ctx, db, dataDir, log, ring); err != nil {
		return err
	}
	key, err := secretKey(dataDir)
	if err != nil {
		return err
	}

	proxies, err := server.ParseProxies(os.Getenv("STRAY_TRUSTED_PROXIES"))
	if err != nil {
		return fmt.Errorf("STRAY_TRUSTED_PROXIES: %w", err)
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		if gw := server.DefaultGateway(); gw.IsValid() {
			proxies = append(proxies, netip.PrefixFrom(gw, gw.BitLen()))
		}
	}
	log.Info("trusted proxies", "ranges", proxies)

	offline := os.Getenv("STRAY_OFFLINE") == "1"
	if offline {
		log.Info("offline mode: no forge calls, notifications or backups")
	}
	s := &server.Server{DB: db, Log: log, SecretKey: key, DataDir: dataDir,
		TailscaleSocket: env("STRAY_TAILSCALE_SOCKET", server.DefaultTailscaleSocket), HostPort: os.Getenv("STRAY_HOST_PORT"), TrustedProxies: proxies,
		Logs: ring, Offline: offline, EnvSettings: envKeys, StartedAt: time.Now()}
	srv := &http.Server{
		Addr:              listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.Start()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", listen, "data", dataDir, "version", version.Version)

	select {
	case err := <-errc: // couldn't listen, or stopped listening
		return errors.Join(err, shutdown(srv, s))
	case <-ctx.Done():
	}
	stop() // a second Ctrl-C quits at once
	log.Info("shutting down")
	began := time.Now()
	if err := shutdown(srv, s); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("stopped", "took", time.Since(began).Round(time.Millisecond))
	return nil
}

// Together under Docker's 10s grace period before SIGKILL. Normally a stop
// takes milliseconds.
const (
	requestsTimeout = 5 * time.Second // for open requests to finish
	jobsTimeout     = 3 * time.Second // then for background jobs; over server's notifyGrace
)

// shutdown stops the server in order: tell everything to stop, let requests
// finish, then background jobs. After it the caller can close the database.
func shutdown(srv *http.Server, s *server.Server) error {
	s.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), requestsTimeout)
	defer cancel()
	err := srv.Shutdown(ctx)
	if err != nil {
		err = fmt.Errorf("requests still running: %w", err)
		srv.Close() // cancels them
	}
	ctx, cancel = context.WithTimeout(context.Background(), jobsTimeout)
	defer cancel()
	return errors.Join(err, s.Wait(ctx))
}

// firstPassword gives the first admin a password on the first start with
// accounts. After that the one in the database is the only one: the
// variable is ignored, so it can't undo a password change.
func firstPassword(ctx context.Context, db *sql.DB, dataDir string, log *slog.Logger, ring *server.LogRing) error {
	pw := os.Getenv("STRAY_ADMIN_PASSWORD")
	if pw != "" {
		ring.Redact(pw)
	}
	need, err := server.NeedsAdminPassword(ctx, db)
	if err != nil || !need {
		return err
	}
	if pw == "" {
		if pw, err = generatedPassword(dataDir); err != nil {
			return err
		}
		ring.Redact(pw) // stdout keeps it; the logs API must not
		log.Warn("STRAY_ADMIN_PASSWORD not set; using generated password from " + filepath.Join(dataDir, "admin-password") + ": " + pw)
	}
	name, err := server.SetInitialAdminPassword(ctx, db, os.Getenv("STRAY_ADMIN_USER"), pw)
	if err != nil {
		return err
	}
	log.Info("admin password set; change it on the Account page", "user", name)
	return nil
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
	v := os.Getenv("STRAY_SECRET_KEY")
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
