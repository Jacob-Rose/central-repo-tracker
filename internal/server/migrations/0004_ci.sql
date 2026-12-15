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
