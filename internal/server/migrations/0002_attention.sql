CREATE TABLE attention_items (
    id          INTEGER PRIMARY KEY,
    rule        TEXT NOT NULL,
    subject     TEXT NOT NULL,      -- "checkout:<id>", "device:<id>", "repo:<id>"
    repo_id     INTEGER,
    severity    TEXT NOT NULL CHECK (severity IN ('info', 'warn', 'alert')),
    title       TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    hint        TEXT NOT NULL DEFAULT '', -- e.g. a command to copy
    fingerprint TEXT NOT NULL DEFAULT '', -- state the item was raised for
    first_seen  INTEGER NOT NULL,
    last_seen   INTEGER NOT NULL,
    resolved_at INTEGER,
    dismissed   INTEGER NOT NULL DEFAULT 0,
    notified_at INTEGER
);
CREATE UNIQUE INDEX attention_open ON attention_items(rule, subject) WHERE resolved_at IS NULL;
CREATE INDEX attention_resolved ON attention_items(resolved_at);
