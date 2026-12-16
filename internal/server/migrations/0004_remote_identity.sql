-- Other names a forge answers to (Tailscale name, LAN IP, ssh alias). A remote
-- URL on any of these hosts whose path names one of the account's repos is
-- that repo. source 'api': seen in the forge's own repo URLs; 'user': entered
-- or accepted on the Forges page. Aliases are per host, never per repo.
CREATE TABLE forge_host_aliases (
    account_id INTEGER NOT NULL REFERENCES forge_accounts(id) ON DELETE CASCADE,
    host       TEXT NOT NULL,
    source     TEXT NOT NULL CHECK (source IN ('api', 'user')),
    PRIMARY KEY (account_id, host)
);
CREATE INDEX forge_host_aliases_host ON forge_host_aliases(host);

-- Suggested aliases the user turned down.
CREATE TABLE forge_alias_rejections (
    account_id INTEGER NOT NULL REFERENCES forge_accounts(id) ON DELETE CASCADE,
    host       TEXT NOT NULL,
    PRIMARY KEY (account_id, host)
);

-- How often a pull mirror fetches its original, in seconds (Gitea).
ALTER TABLE forge_repos ADD COLUMN mirror_interval INTEGER NOT NULL DEFAULT 0;

-- When a repo's remotes started to disagree on a branch, for the grace
-- period before remotes_diverged is raised. fingerprint: the remotes that lag.
CREATE TABLE remote_divergence (
    repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    branch      TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    since       INTEGER NOT NULL,
    PRIMARY KEY (repo_id, branch)
);

-- Earlier forge syncs recorded Gitea's git@localhost:… ssh URLs as names for
-- its repos; localhost means a different machine on every device. Devices
-- that really use such a remote record it again on their next report.
DELETE FROM repo_identities WHERE kind = 'remote_url' AND (value LIKE 'localhost/%' OR value LIKE '127.0.0.1/%');
