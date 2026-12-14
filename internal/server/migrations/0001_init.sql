-- Core schema. See docs/sync-design.md §6.

CREATE TABLE devices (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name           text NOT NULL,
    os             text NOT NULL DEFAULT '',
    arch           text NOT NULL DEFAULT '',
    token_hash     bytea NOT NULL UNIQUE,          -- sha256 of the device token
    agent_version  text NOT NULL DEFAULT '',
    skew_s         integer NOT NULL DEFAULT 0,     -- server_now - agent_now
    last_seen      timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    revoked_at     timestamptz
);

CREATE TABLE enroll_codes (
    code_hash   bytea PRIMARY KEY,
    expires_at  timestamptz NOT NULL,
    used_at     timestamptz
);

CREATE TABLE repos (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    display_name  text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- Any matching identity maps a checkout or forge repo onto a canonical repo.
CREATE TABLE repo_identities (
    repo_id  uuid NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    kind     text NOT NULL CHECK (kind IN ('root_commit', 'remote_url', 'forge_repo')),
    value    text NOT NULL,
    PRIMARY KEY (kind, value)
);
CREATE INDEX repo_identities_repo ON repo_identities(repo_id);

CREATE TABLE checkouts (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    device_id       uuid NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    key             text NOT NULL,                  -- agent-generated, opaque
    repo_id         uuid REFERENCES repos(id) ON DELETE SET NULL,
    kind            text NOT NULL CHECK (kind IN ('main', 'linked-worktree', 'standalone-clone')),
    parent_id       uuid REFERENCES checkouts(id) ON DELETE SET NULL,
    display_path    text NOT NULL DEFAULT '',
    state           jsonb NOT NULL,
    state_hash      text NOT NULL,
    last_seq        bigint NOT NULL,
    observed_at     timestamptz NOT NULL,
    dirty_since     timestamptz,
    is_dirty        boolean NOT NULL DEFAULT false,
    has_unpushed    boolean NOT NULL DEFAULT false,
    has_local_only  boolean NOT NULL DEFAULT false,
    agent_tool      text,
    status          text NOT NULL DEFAULT 'live'
                    CHECK (status IN ('live', 'stale', 'missing', 'offline', 'deleted')),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (device_id, key)
);
CREATE INDEX checkouts_repo ON checkouts(repo_id);
CREATE INDEX checkouts_attention ON checkouts(is_dirty, has_unpushed, has_local_only) WHERE status = 'live';

CREATE TABLE repo_refs (
    checkout_id  uuid PRIMARY KEY REFERENCES checkouts(id) ON DELETE CASCADE,
    branches     jsonb NOT NULL,
    last_seq     bigint NOT NULL,
    observed_at  timestamptz NOT NULL
);

-- History: only the fields that changed between consecutive states.
CREATE TABLE checkout_events (
    id           bigserial PRIMARY KEY,
    checkout_id  uuid NOT NULL REFERENCES checkouts(id) ON DELETE CASCADE,
    at           timestamptz NOT NULL,
    from_hash    text,
    to_hash      text NOT NULL,
    change       jsonb NOT NULL
);
CREATE INDEX checkout_events_checkout_at ON checkout_events(checkout_id, at DESC);

CREATE TABLE compare_cache (
    repo_id   uuid NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    base_oid  text NOT NULL,
    head_oid  text NOT NULL,
    ahead     integer NOT NULL,
    behind    integer NOT NULL,
    PRIMARY KEY (repo_id, base_oid, head_oid)
);

CREATE TABLE attention_items (
    id           bigserial PRIMARY KEY,
    rule         text NOT NULL,
    subject_id   uuid NOT NULL,
    severity     text NOT NULL CHECK (severity IN ('info', 'warn', 'alert')),
    detail       jsonb NOT NULL DEFAULT '{}',
    first_seen   timestamptz NOT NULL DEFAULT now(),
    last_seen    timestamptz NOT NULL DEFAULT now(),
    resolved_at  timestamptz,
    notified_at  timestamptz
);
CREATE UNIQUE INDEX attention_open ON attention_items(rule, subject_id) WHERE resolved_at IS NULL;
