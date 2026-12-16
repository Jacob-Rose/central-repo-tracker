-- Each repo copy's recent commit graph (proto.RepoRefs.Graph), JSON
-- []proto.GraphCommit; '[]' from agents that don't send one.
ALTER TABLE repo_refs ADD COLUMN graph TEXT NOT NULL DEFAULT '[]';
