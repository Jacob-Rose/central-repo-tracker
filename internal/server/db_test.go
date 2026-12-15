package server

import (
	"context"
	"testing"
)

// Rebuilding forge_accounts (0007) must not cascade-delete forge repos.
func TestForgeKindsMigrationKeepsData(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO forge_accounts (id, kind, base_url, host, token_enc, created_at) VALUES (7, 'github', 'https://github.com', 'github.com', x'00', 1)`)
	db.Exec(`INSERT INTO forge_repos (account_id, full_name, norm_url, html_url) VALUES (7, 'me/a', 'github.com/me/a', 'https://github.com/me/a')`)
	db.Exec(`INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES ((SELECT id FROM forge_repos), 'main', 'abc')`)

	// Re-run the rebuild against populated tables.
	db.Exec(`DELETE FROM schema_migrations WHERE name = '0007_forge_kinds.sql'`)
	if applied, err := Migrate(ctx, db); err != nil || len(applied) != 1 {
		t.Fatalf("re-migrate: %v %v", applied, err)
	}
	var repos, branches int
	db.QueryRow(`SELECT COUNT(*) FROM forge_repos`).Scan(&repos)
	db.QueryRow(`SELECT COUNT(*) FROM forge_branches`).Scan(&branches)
	if repos != 1 || branches != 1 {
		t.Fatalf("data lost: %d repos, %d branches", repos, branches)
	}
	if _, err := db.Exec(`INSERT INTO forge_accounts (kind, base_url, host, token_enc, created_at) VALUES ('gitlab', 'https://gitlab.com', 'gitlab.com', x'00', 1)`); err != nil {
		t.Fatalf("gitlab kind rejected: %v", err)
	}
	// Foreign keys are back on: deleting the account cascades.
	db.Exec(`DELETE FROM forge_accounts WHERE id = 7`)
	db.QueryRow(`SELECT COUNT(*) FROM forge_repos`).Scan(&repos)
	if repos != 0 {
		t.Fatal("foreign keys not re-enabled after migration")
	}
}
