-- Two-factor sign-in with an authenticator app (docs/multi-user.md). Tables
-- of their own, so the sanitized export leaves them out whole.
CREATE TABLE user_totp (
    user_id    INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret_enc BLOB NOT NULL,              -- encrypted like forge tokens
    enabled_at INTEGER NOT NULL DEFAULT 0, -- 0 = set up, but no code entered yet
    last_step  INTEGER NOT NULL DEFAULT 0  -- time step of the last code used: each works once
);

-- For when the app is lost. Single use; hash stored.
CREATE TABLE user_recovery_codes (
    user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash TEXT NOT NULL,
    used_at   INTEGER,
    PRIMARY KEY (user_id, code_hash)
);

-- Sign-ins with the right password that still need a code.
CREATE TABLE login_steps (
    token_hash TEXT PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
);
