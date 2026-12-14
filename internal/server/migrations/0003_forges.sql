CREATE TABLE forge_accounts (
    id         INTEGER PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('github', 'gitea')),
    base_url   TEXT NOT NULL,
    host       TEXT NOT NULL,
    username   TEXT NOT NULL DEFAULT '',
    token_enc  BLOB NOT NULL,          -- AES-GCM, key from RT_SECRET_KEY / secret.key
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
