-- Read-only API tokens (Settings → Read-only access). Only the SHA-256 of
-- the token is stored; the token itself is shown once when created.
CREATE TABLE api_tokens (
    id           INTEGER PRIMARY KEY,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    scope        TEXT NOT NULL CHECK (scope IN ('read')),
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER,                    -- NULL = never
    last_used_at INTEGER NOT NULL DEFAULT 0,
    last_used_ip TEXT NOT NULL DEFAULT '',
    revoked_at   INTEGER
);
