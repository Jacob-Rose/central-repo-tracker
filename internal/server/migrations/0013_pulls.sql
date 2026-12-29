-- Open pull requests, as each forge account lists them.
CREATE TABLE forge_pulls (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    number        INTEGER NOT NULL,
    title         TEXT NOT NULL,
    url           TEXT NOT NULL,
    author        TEXT NOT NULL,
    head          TEXT NOT NULL,             -- branch
    base          TEXT NOT NULL,
    fork          INTEGER NOT NULL DEFAULT 0, -- head is in another repo
    draft         INTEGER NOT NULL DEFAULT 0,
    reviewers     TEXT NOT NULL DEFAULT '[]', -- JSON: asked and not answered
    review        TEXT NOT NULL DEFAULT '',   -- '' | approved | changes
    created_at    INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0,
    reviewed_at   INTEGER NOT NULL DEFAULT 0, -- updated_at when the reviews were read
    PRIMARY KEY (forge_repo_id, number)
);

-- Why its pull requests can't be read ('' = they can).
ALTER TABLE forge_repos ADD COLUMN pulls_error TEXT NOT NULL DEFAULT '';
