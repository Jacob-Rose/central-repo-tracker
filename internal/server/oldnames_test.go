package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A server that was killed leaves changes only in the write-ahead log.
func TestAdoptOldFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := t.TempDir()
	db, err := OpenDB(live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := setSetting(ctx, db, "public_url", "https://kept.example"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(live, dbFile+"-wal")); err != nil || fi.Size() == 0 {
		t.Fatalf("this test needs changes in the log: %v", err)
	}

	for _, interrupted := range []bool{false, true} {
		old := t.TempDir()
		cp := func(from, to string) {
			t.Helper()
			b, err := os.ReadFile(filepath.Join(live, from))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(old, to), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cp(dbFile, oldDBFile)
		if interrupted {
			cp(dbFile+"-wal", dbFile+"-wal")
		} else {
			cp(dbFile+"-wal", oldDBFile+"-wal")
			cp(dbFile+"-shm", oldDBFile+"-shm")
		}
		if err := os.Mkdir(filepath.Join(old, "backups"), 0o700); err != nil {
			t.Fatal(err)
		}
		cp(dbFile, filepath.Join("backups", "rtd-2026-12-31.db"))

		for range 2 { // and opening it again changes nothing
			db, err := OpenDB(old)
			if err != nil {
				t.Fatal(err)
			}
			var v string
			if err := db.QueryRow(`SELECT v FROM settings WHERE k = 'public_url'`).Scan(&v); err != nil || v != "https://kept.example" {
				t.Fatalf("interrupted %v: %q, %v", interrupted, v, err)
			}
			db.Close()
		}
		if left, _ := filepath.Glob(filepath.Join(old, "*rtd*")); len(left) != 0 {
			t.Errorf("left %v", left)
		}
		if _, err := os.Stat(filepath.Join(old, "backups", "stray-2026-12-31.db")); err != nil {
			t.Error(err)
		}
	}
}
