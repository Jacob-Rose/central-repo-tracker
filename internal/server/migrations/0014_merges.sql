-- Merged pull requests: the commit each branch landed as, which git itself
-- doesn't record for squash and rebase merges. Drawn in the commit graph.
CREATE TABLE forge_merges (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    number        INTEGER NOT NULL,
    head          TEXT NOT NULL,    -- branch
    head_oid      TEXT NOT NULL,    -- its tip when merged
    landed_oid    TEXT NOT NULL,    -- the commit on the base branch
    merged_at     INTEGER NOT NULL,
    PRIMARY KEY (forge_repo_id, number)
);

-- pushed_at when they were last read (-1: never).
ALTER TABLE forge_repos ADD COLUMN merges_at INTEGER NOT NULL DEFAULT -1;
