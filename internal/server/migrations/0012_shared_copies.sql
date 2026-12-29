-- One folder on a drive that several devices use (a dual boot, a drive that
-- moves between computers): every device's row for it has the same key
-- (proto.Snapshot.SharedKey), and the server shows the newest report.
ALTER TABLE checkouts ADD COLUMN shared_key TEXT NOT NULL DEFAULT '';
-- Set when a deleted checkout was seen to be gone from its drive
-- (proto.Tombstone.Gone), so it's gone for every device that shares it.
ALTER TABLE checkouts ADD COLUMN gone INTEGER NOT NULL DEFAULT 0;
CREATE INDEX checkouts_shared ON checkouts(shared_key) WHERE shared_key != '';
