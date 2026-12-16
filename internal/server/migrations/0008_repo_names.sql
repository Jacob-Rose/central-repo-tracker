-- Project names and URLs. repos.name stays the automatic name (the first
-- copy's), which identity matching compares; title is the name the user gave
-- the project ('' = use name). slug is the project's URL (/repos/<slug>),
-- made from the shown name; slugs are filled in by Migrate after this file.
ALTER TABLE repos ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE repos ADD COLUMN slug TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX repos_slug ON repos(slug) WHERE slug != '';

-- Earlier URLs of a project: slugs from before a rename, and those of repos
-- merged into it, so old links keep working.
CREATE TABLE repo_slugs (
    slug    TEXT PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE
);
CREATE INDEX repo_slugs_repo ON repo_slugs(repo_id);
