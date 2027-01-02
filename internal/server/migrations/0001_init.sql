-- Schema (SQLite). See docs/sync-design.md §6. Times are unix seconds.
-- Later changes go in new numbered files; this one is never edited once released.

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

-- remote_url identities merge repos; root_commit merges only together with a
-- matching name (or for repos with no remotes).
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
    remotes      TEXT NOT NULL DEFAULT '[]', -- JSON []proto.RemoteInfo
    fetched_at   INTEGER NOT NULL DEFAULT 0, -- last git fetch on the device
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

-- Remote URLs the user split apart ("not the same project"). Stored in both
-- orders; automatic merging never joins repos holding a separated pair.
CREATE TABLE repo_separations (
    a TEXT NOT NULL,
    b TEXT NOT NULL,
    PRIMARY KEY (a, b)
);

-- Attention inbox.
CREATE TABLE attention_items (
    id          INTEGER PRIMARY KEY,
    rule        TEXT NOT NULL,
    subject     TEXT NOT NULL,      -- "checkout:<id>", "device:<id>", "repo:<id>"
    repo_id     INTEGER,
    severity    TEXT NOT NULL CHECK (severity IN ('info', 'warn', 'alert')),
    title       TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    hint        TEXT NOT NULL DEFAULT '', -- e.g. a command to copy
    fingerprint TEXT NOT NULL DEFAULT '', -- state the item was raised for
    first_seen  INTEGER NOT NULL,
    last_seen   INTEGER NOT NULL,
    resolved_at INTEGER,
    dismissed   INTEGER NOT NULL DEFAULT 0,
    notified_at INTEGER
);
CREATE UNIQUE INDEX attention_open ON attention_items(rule, subject) WHERE resolved_at IS NULL;
CREATE INDEX attention_resolved ON attention_items(resolved_at);

-- Forges: accounts (or single repos for kind 'git'), their repos and branches.
CREATE TABLE forge_accounts (
    id         INTEGER PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('github', 'gitea', 'gitlab', 'git')),
    base_url   TEXT NOT NULL,
    host       TEXT NOT NULL,
    username   TEXT NOT NULL DEFAULT '',
    token_enc  BLOB NOT NULL,          -- AES-GCM, key from STRAY_SECRET_KEY / secret.key
    last_sync  INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);

CREATE TABLE forge_repos (
    id              INTEGER PRIMARY KEY,
    account_id      INTEGER NOT NULL REFERENCES forge_accounts(id) ON DELETE CASCADE,
    repo_id         INTEGER REFERENCES repos(id) ON DELETE SET NULL,
    full_name       TEXT NOT NULL,
    norm_url        TEXT NOT NULL,     -- host/owner/name, same normalization as agents
    html_url        TEXT NOT NULL,
    default_branch  TEXT NOT NULL DEFAULT '',
    description     TEXT NOT NULL DEFAULT '',
    private         INTEGER NOT NULL DEFAULT 0,
    archived        INTEGER NOT NULL DEFAULT 0,
    fork            INTEGER NOT NULL DEFAULT 0,
    mirror          INTEGER NOT NULL DEFAULT 0,
    pushed_at       INTEGER NOT NULL DEFAULT 0,
    branches_at     INTEGER NOT NULL DEFAULT 0, -- pushed_at when branches were last fetched
    UNIQUE (account_id, full_name)
);
CREATE INDEX forge_repos_norm ON forge_repos(norm_url);
CREATE INDEX forge_repos_repo ON forge_repos(repo_id);

CREATE TABLE forge_branches (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    oid           TEXT NOT NULL,
    PRIMARY KEY (forge_repo_id, name)
);

-- Results for (base, head) SHA pairs never change, so they're cached.
CREATE TABLE compare_cache (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    base          TEXT NOT NULL,
    head          TEXT NOT NULL,
    ahead         INTEGER NOT NULL,
    behind        INTEGER NOT NULL,
    found         INTEGER NOT NULL,      -- 0: a commit is unknown to the forge
    fetched_at    INTEGER NOT NULL,
    PRIMARY KEY (forge_repo_id, base, head)
);

-- CI results posted by the repo-tracker action (POST /v1/ci).
CREATE TABLE ci_status (
    id        INTEGER PRIMARY KEY,
    repo_id   INTEGER REFERENCES repos(id) ON DELETE CASCADE,
    norm_url  TEXT NOT NULL,
    branch    TEXT NOT NULL,
    workflow  TEXT NOT NULL DEFAULT '',
    sha       TEXT NOT NULL DEFAULT '',
    status    TEXT NOT NULL,   -- success|failure|cancelled|running
    url       TEXT NOT NULL DEFAULT '',
    at        INTEGER NOT NULL,
    UNIQUE (norm_url, branch, workflow)
);
CREATE INDEX ci_status_repo ON ci_status(repo_id);
