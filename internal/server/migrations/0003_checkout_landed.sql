-- Set when a deleted linked worktree's branch, unfinished work included,
-- had landed on the default branch (proto.Tombstone.Landed): nothing was lost.
ALTER TABLE checkouts ADD COLUMN landed INTEGER NOT NULL DEFAULT 0;
