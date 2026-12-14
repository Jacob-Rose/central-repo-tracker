-- Core schema (SQLite). See docs/sync-design.md §6. Times are unix seconds.

CREATE TABLE settings (k TEXT PRIMARY KEY, v TEXT NOT NULL);

CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL
);

CREATE TABLE devices (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    os            TEXT NOT NULL DEFAULT '',
    arch          TEXT NOT NULL DEFAULT '',
    token_hash    TEXT NOT NULL UNIQUE,
    agent_version TEXT NOT NULL DEFAULT '',
    skew_s        INTEGER NOT NULL DEFAULT 0,
    queue_depth   INTEGER NOT NULL DEFAULT 0,
    last_seen     INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    revoked_at    INTEGER
);

CREATE TABLE enroll_codes (
    code_hash  TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL,
    used_at    INTEGER
);

CREATE TABLE repos (
    id         INTEGER PRIMARY KEY,
    name       TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

-- remote_url identities merge repos; root_commit only matches repos with no remotes.
CREATE TABLE repo_identities (
    kind    TEXT NOT NULL CHECK (kind IN ('remote_url', 'root_commit')),
    value   TEXT NOT NULL,
    repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    PRIMARY KEY (kind, value)
);
CREATE INDEX repo_identities_repo ON repo_identities(repo_id);

CREATE TABLE checkouts (
    id            INTEGER PRIMARY KEY,
    device_id     TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    key           TEXT NOT NULL,
    repo_id       INTEGER REFERENCES repos(id) ON DELETE SET NULL,
    kind          TEXT NOT NULL,
    parent_key    TEXT NOT NULL DEFAULT '',
    name          TEXT NOT NULL DEFAULT '',
    display_path  TEXT NOT NULL DEFAULT '',
    branch        TEXT NOT NULL DEFAULT '',
    head_oid      TEXT NOT NULL DEFAULT '',
    state         TEXT NOT NULL,          -- full snapshot JSON
    state_hash    TEXT NOT NULL,
    last_seq      INTEGER NOT NULL,
    observed_at   INTEGER NOT NULL,       -- server clock (skew-corrected)
    dirty_since   INTEGER NOT NULL DEFAULT 0,
    last_activity INTEGER NOT NULL DEFAULT 0,
    is_dirty      INTEGER NOT NULL DEFAULT 0,
    ahead         INTEGER NOT NULL DEFAULT 0,
    agent_tool    TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'live' CHECK (status IN ('live', 'offline', 'deleted')),
    updated_at    INTEGER NOT NULL,
    UNIQUE (device_id, key)
);
CREATE INDEX checkouts_repo ON checkouts(repo_id);

CREATE TABLE repo_refs (
    device_id    TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    checkout_key TEXT NOT NULL,
    branches     TEXT NOT NULL,            -- JSON []proto.Branch
    last_seq     INTEGER NOT NULL,
    observed_at  INTEGER NOT NULL,
    PRIMARY KEY (device_id, checkout_key)
);

CREATE TABLE checkout_events (
    id          INTEGER PRIMARY KEY,
    checkout_id INTEGER NOT NULL REFERENCES checkouts(id) ON DELETE CASCADE,
    at          INTEGER NOT NULL,
    summary     TEXT NOT NULL
);
CREATE INDEX checkout_events_checkout_at ON checkout_events(checkout_id, at DESC);
