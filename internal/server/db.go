package server

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// OpenDB opens (creating if needed) the server database in dataDir. SQLite in
// WAL mode: one file, no separate database container, tiny footprint.
func OpenDB(dataDir string) (*sql.DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	if err := adoptOldFiles(dataDir); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dataDir, dbFile) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(1)&_pragma=cache_size(-8000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A handful of connections: WAL readers run concurrently, writers queue on
	// busy_timeout. Plenty for a team on a NAS.
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Migrate applies embedded migrations not yet recorded. Files are applied in
// name order, each in its own transaction, and never edited once released.
func Migrate(ctx context.Context, db *sql.DB) ([]string, error) {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return nil, err
	}
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var applied []string
	for _, path := range names {
		name := strings.TrimPrefix(path, "migrations/")
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name).Scan(&exists); err != nil {
			return applied, err
		}
		if exists > 0 {
			continue
		}
		body, err := migrationsFS.ReadFile(path)
		if err != nil {
			return applied, err
		}
		if err := applyMigration(ctx, db, name, string(body)); err != nil {
			return applied, err
		}
		applied = append(applied, name)
	}
	return applied, backfillSlugs(ctx, db)
}

func applyMigration(ctx context.Context, db *sql.DB, name, body string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, body); err != nil {
		return fmt.Errorf("migration %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`, name, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func getSetting(ctx context.Context, db *sql.DB, k string) string {
	var v string
	_ = db.QueryRowContext(ctx, `SELECT v FROM settings WHERE k = ?`, k).Scan(&v)
	return v
}

func setSetting(ctx context.Context, db *sql.DB, k, v string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

// SettingsFromEnv lets a deployment pin settings via environment variables
// (STRAY_NTFY_URL, STRAY_WEBHOOK_SECRET, STRAY_CI_TOKEN, STRAY_PUBLIC_URL, …): any
// STRAY_<KEY> matching a setting is written at startup, overriding the UI.
func SettingsFromEnv(ctx context.Context, db *sql.DB, getenv func(string) string) ([]string, error) {
	var set []string
	for k := range settingDefaults {
		if v := getenv("STRAY_" + strings.ToUpper(k)); v != "" {
			if err := setSetting(ctx, db, k, v); err != nil {
				return set, err
			}
			set = append(set, k)
		}
	}
	// Notification settings belong to a user: the environment's are the
	// first admin's.
	for k := range userSettingDefaults {
		if v := getenv("STRAY_" + strings.ToUpper(k)); v != "" {
			var id int64
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(`+firstAdminSQL+`, 0)`).Scan(&id); err != nil {
				return set, err
			}
			if err := setUserSetting(ctx, db, id, k, v); err != nil {
				return set, err
			}
			set = append(set, k)
		}
	}
	return set, nil
}
