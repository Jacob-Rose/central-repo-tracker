-- rt:foreign-keys-off
-- Allow more forge kinds: GitLab, and "git" (any git server over HTTPS,
-- one repo URL per entry). SQLite can't alter a CHECK, so rebuild the table.
CREATE TABLE forge_accounts_new (
    id         INTEGER PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('github', 'gitea', 'gitlab', 'git')),
    base_url   TEXT NOT NULL,
    host       TEXT NOT NULL,
    username   TEXT NOT NULL DEFAULT '',
    token_enc  BLOB NOT NULL,
    last_sync  INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);
INSERT INTO forge_accounts_new SELECT id, kind, base_url, host, username, token_enc, last_sync, last_error, created_at FROM forge_accounts;
DROP TABLE forge_accounts;
ALTER TABLE forge_accounts_new RENAME TO forge_accounts;
