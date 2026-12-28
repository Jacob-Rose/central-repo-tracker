-- User accounts (docs/multi-user.md). One server is one organization.
CREATE TABLE users (
    id                   INTEGER PRIMARY KEY,
    username             TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name         TEXT NOT NULL DEFAULT '',
    role                 TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    -- argon2id PHC string. '' = never set (the first admin before the server
    -- has started once, and every user in a sanitized copy); '!' = locked
    -- until the user opens their setup or reset link.
    password_hash        TEXT NOT NULL DEFAULT '',
    must_change_password INTEGER NOT NULL DEFAULT 0,
    org_view             INTEGER NOT NULL DEFAULT 0, -- "Show people in org" is ticked
    created_at           INTEGER NOT NULL,
    last_login_at        INTEGER NOT NULL DEFAULT 0,
    disabled_at          INTEGER
);

-- One-time links: account setup and password reset. Shown once, hash stored.
CREATE TABLE user_tokens (
    token_hash TEXT PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    purpose    TEXT NOT NULL CHECK (purpose IN ('setup', 'reset')),
    created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
    expires_at INTEGER NOT NULL,
    used_at    INTEGER
);
CREATE INDEX user_tokens_user ON user_tokens(user_id);

CREATE TABLE user_settings (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    k       TEXT NOT NULL,             -- ntfy_url, notify_min, notify_all
    v       TEXT NOT NULL,
    PRIMARY KEY (user_id, k)
);

-- A repo is personal (org = 0: only people who have it know of it) or the
-- organization's (org = 1, set by admins: every member can open it, and
-- people's copies of it are shared). A repo_sharing row is a user's own choice
-- about their copies, which overrides that.
ALTER TABLE repos ADD COLUMN org INTEGER NOT NULL DEFAULT 0;
CREATE TABLE repo_sharing (
    repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    share   INTEGER NOT NULL,
    PRIMARY KEY (repo_id, user_id)
);
CREATE INDEX repo_sharing_user ON repo_sharing(user_id);

-- Members asking for a repo to become the organization's.
CREATE TABLE repo_requests (
    id         INTEGER PRIMARY KEY,
    repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    note       TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    decided_at INTEGER,                -- NULL: waiting
    approved   INTEGER NOT NULL DEFAULT 0,
    UNIQUE (repo_id, user_id)
);
CREATE INDEX repo_requests_user ON repo_requests(user_id);

CREATE TABLE audit_log (
    id     INTEGER PRIMARY KEY,
    at     INTEGER NOT NULL,
    actor  INTEGER REFERENCES users(id) ON DELETE SET NULL,
    action TEXT NOT NULL,              -- user.create, user.role, login.fail, …
    target TEXT NOT NULL DEFAULT '',   -- a username or device name, kept after deletion
    ip     TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at);

-- The first admin; the server sets its password at startup.
INSERT INTO users (id, username, role, created_at)
VALUES (1, 'admin', 'admin', CAST(strftime('%s', 'now') AS INTEGER));

-- Owners. Everything that exists belongs to the first admin.
ALTER TABLE sessions        ADD COLUMN user_id    INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE sessions        ADD COLUMN auth_at    INTEGER NOT NULL DEFAULT 0; -- password last entered
ALTER TABLE sessions        ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions        ADD COLUMN ip         TEXT NOT NULL DEFAULT '';
ALTER TABLE devices         ADD COLUMN user_id    INTEGER REFERENCES users(id);
ALTER TABLE devices         ADD COLUMN private    INTEGER NOT NULL DEFAULT 0; -- never shown to other members
ALTER TABLE enroll_codes    ADD COLUMN user_id    INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE api_tokens      ADD COLUMN user_id    INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE forge_accounts  ADD COLUMN user_id    INTEGER REFERENCES users(id) ON DELETE CASCADE; -- NULL = org-wide
ALTER TABLE attention_items ADD COLUMN user_id    INTEGER; -- NULL = about the repo, not one person's copy
UPDATE sessions SET user_id = 1;
UPDATE devices SET user_id = 1;
UPDATE enroll_codes SET user_id = 1;
UPDATE api_tokens SET user_id = 1;
UPDATE forge_accounts SET user_id = 1;
UPDATE attention_items SET user_id = 1 WHERE subject LIKE 'checkout:%' OR subject LIKE 'device:%';
CREATE INDEX devices_user ON devices(user_id);
CREATE INDEX sessions_user ON sessions(user_id);

-- Notifications are per user now.
INSERT INTO user_settings (user_id, k, v) SELECT 1, k, v FROM settings WHERE k IN ('ntfy_url', 'notify_min') AND v != '';
DELETE FROM settings WHERE k IN ('ntfy_url', 'notify_min');
