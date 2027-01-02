package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

func TestDailyBackup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	data := t.TempDir()
	db2, err := OpenDB(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	Migrate(ctx, db2)
	setSetting(ctx, db2, "ntfy_url", "https://ntfy.example/x")

	s := &Server{DB: db2, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DataDir: data}
	s.dailyBackup(ctx)
	s.dailyBackup(ctx) // once per day
	backups, _ := filepath.Glob(filepath.Join(data, "backups", "stray-*.db"))
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	b, err := sql.Open("sqlite", "file:"+backups[0]+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var v string
	if err := b.QueryRow(`SELECT v FROM settings WHERE k = 'ntfy_url'`).Scan(&v); err != nil || v == "" {
		t.Fatalf("backup unreadable: %v", err)
	}
}
