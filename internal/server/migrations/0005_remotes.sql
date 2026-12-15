-- Per-remote state from devices (see proto.RepoRefs.Remotes).
ALTER TABLE repo_refs ADD COLUMN remotes TEXT NOT NULL DEFAULT '[]';
ALTER TABLE repo_refs ADD COLUMN fetched_at INTEGER NOT NULL DEFAULT 0;
