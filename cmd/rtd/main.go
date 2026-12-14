// rtd is the repo-tracker server.
//
// Configuration (environment):
//
//	RT_DATABASE_URL  Postgres URL (required), e.g. postgres://rt:rt@db:5432/rt
//	RT_LISTEN        listen address (default :8080)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"repotracker/internal/server"
	"repotracker/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println("rtd", version.String())
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	dbURL := os.Getenv("RT_DATABASE_URL")
	if dbURL == "" {
		return errors.New("RT_DATABASE_URL is required")
	}
	listen := os.Getenv("RT_LISTEN")
	if listen == "" {
		listen = ":8080"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := connectWithRetry(ctx, log, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()

	applied, err := server.Migrate(ctx, db)
	if err != nil {
		return err
	}
	log.Info("migrations", "applied", applied)

	srv := &http.Server{
		Addr:              listen,
		Handler:           (&server.Server{DB: db, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", listen, "version", version.Version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// connectWithRetry waits for Postgres, which often starts after us in compose.
func connectWithRetry(ctx context.Context, log *slog.Logger, url string) (*pgxpool.Pool, error) {
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = db.Ping(pingCtx)
		cancel()
		if err == nil {
			return db, nil
		}
		if attempt == 30 {
			db.Close()
			return nil, fmt.Errorf("database unreachable after %d attempts: %w", attempt, err)
		}
		log.Warn("waiting for database", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			db.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
