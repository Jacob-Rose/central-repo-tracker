package server

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs only when RT_TEST_DATABASE_URL points at a throwaway Postgres
// (CI provides one). The database is wiped first.
func TestMigrateIdempotent(t *testing.T) {
	url := os.Getenv("RT_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("RT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}

	first, err := Migrate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) == 0 {
		t.Fatal("expected migrations to apply on an empty database")
	}
	second, err := Migrate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Fatalf("second run re-applied %v", second)
	}
}
