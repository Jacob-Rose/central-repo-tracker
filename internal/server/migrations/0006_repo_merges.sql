-- Why two repos became one: a row per automatic merge, so the reason can be
-- read after the fact (GET /api/v1/repos/{id}/explain).
CREATE TABLE repo_merges (
    id     INTEGER PRIMARY KEY,
    at     INTEGER NOT NULL,
    target INTEGER NOT NULL,           -- repo kept
    merged INTEGER NOT NULL,           -- repo folded into it (id no longer exists)
    name   TEXT NOT NULL,              -- merged repo's name, kept for display
    reason TEXT NOT NULL,              -- remote_url | root_commit+name | history | forge_mirror
    detail TEXT NOT NULL DEFAULT ''    -- the URL / root commit that matched
);
CREATE INDEX repo_merges_target ON repo_merges(target);
