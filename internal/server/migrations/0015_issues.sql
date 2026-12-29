-- Open issues, as each forge account lists them.
CREATE TABLE forge_issues (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    number        INTEGER NOT NULL,
    title         TEXT NOT NULL,
    url           TEXT NOT NULL,
    author        TEXT NOT NULL,
    assignees     TEXT NOT NULL DEFAULT '[]', -- JSON: usernames
    labels        TEXT NOT NULL DEFAULT '[]', -- JSON: names
    milestone     TEXT NOT NULL DEFAULT '',
    comments      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (forge_repo_id, number)
);

-- Why its issues can't be read ('' = they can).
ALTER TABLE forge_repos ADD COLUMN issues_error TEXT NOT NULL DEFAULT '';
