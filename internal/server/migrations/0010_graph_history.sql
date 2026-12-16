-- When a copy's commit graph last arrived (0 = never: its agent predates
-- graphs, or sent one to a server that didn't keep it). The server asks
-- agents that send graphs to resend such copies, at most every few hours
-- (graph_asked_at).
ALTER TABLE repo_refs ADD COLUMN graph_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repo_refs ADD COLUMN graph_asked_at INTEGER NOT NULL DEFAULT 0;
UPDATE repo_refs SET graph_at = observed_at WHERE graph != '[]';

-- Older history for the commit graph, read from a forge a page at a time
-- as the graph is scrolled: the default branch from tip, cached (commits
-- never change). forge_history is how far it has been read; a new tip
-- starts it over.
CREATE TABLE forge_commits (
    forge_repo_id INTEGER NOT NULL REFERENCES forge_repos(id) ON DELETE CASCADE,
    oid           TEXT NOT NULL,
    parents       TEXT NOT NULL DEFAULT '', -- space-separated
    at            INTEGER NOT NULL,
    subject       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (forge_repo_id, oid)
);

CREATE TABLE forge_history (
    forge_repo_id INTEGER PRIMARY KEY REFERENCES forge_repos(id) ON DELETE CASCADE,
    tip           TEXT NOT NULL,
    pages         INTEGER NOT NULL DEFAULT 0,  -- pages read from tip
    done          INTEGER NOT NULL DEFAULT 0,  -- reached the first commit
    error         TEXT NOT NULL DEFAULT '',
    fetched_at    INTEGER NOT NULL DEFAULT 0
);
