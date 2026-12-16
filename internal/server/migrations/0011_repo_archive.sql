-- Archived projects (unix time, 0 = not archived): hidden from the dashboard
-- unless asked for, and they raise no attention items.
ALTER TABLE repos ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0;
