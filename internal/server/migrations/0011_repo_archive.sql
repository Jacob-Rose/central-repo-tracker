-- Archived projects (unix time, 0 = not archived): hidden from the dashboard
-- unless asked for, and they raise no attention items. This is the tracker's
-- own status, separate from forge_repos.archived.
ALTER TABLE repos ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0;

-- Once, as a starting point: archive projects that every connected forge has
-- archived and that no device holds a copy of. After this the two statuses
-- are independent: archiving on a forge later changes nothing here, and
-- unarchiving here sticks.
UPDATE repos SET archived_at = CAST(strftime('%s', 'now') AS INTEGER)
WHERE EXISTS (SELECT 1 FROM forge_repos f WHERE f.repo_id = repos.id)
  AND NOT EXISTS (SELECT 1 FROM forge_repos f WHERE f.repo_id = repos.id AND f.archived = 0)
  AND NOT EXISTS (SELECT 1 FROM checkouts c WHERE c.repo_id = repos.id AND c.status != 'deleted');
