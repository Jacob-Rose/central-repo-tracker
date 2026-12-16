# Multi-user and organization view (spec)

Status: **proposed, not started.** Written down now so it can be built in
phases, each one testable on a single machine (see [Testing without a
team](#testing-without-a-team)).

## Goal

Today one server has one admin password and shows everything to whoever
logs in. This spec makes it:

- **Several users** on one server, each with their own login, devices,
  forge accounts, API tokens and notifications.
- **An admin page** where an admin creates users, sets them up, resets
  passwords, disables them, changes roles and revokes their devices.
- **Each user sees only their own space** by default: their devices, their
  checkouts, the repos those belong to and their own attention items.
- **An organization view of a repo**: everyone who works on it, which
  device and branch each person is on, where each branch left the default
  branch, and its state (dirty, unpushed, behind, stale, landed).

Non-goals for now: several organizations on one server, SSO/OIDC, email.
The server runs on a NAS with no mail setup, so nothing here depends on
sending mail.

## Tenancy: one server is one organization

There is no `orgs` table. Everyone with an account on a server belongs to
the same organization. A second organization runs a second server. That
keeps every query a filter on `user_id` instead of `(org_id, user_id)`,
and matches how the server is deployed (one container per NAS). If
several organizations per server are ever needed, an `org_id` column on
`users` and `repos` is the place to start.

## Roles

| Role | Can |
| --- | --- |
| `admin` | Everything a member can, plus: the **Admin** page (users, roles, password resets, sessions, audit log), server settings (thresholds, `public_url`, `webhook_secret`, `ci_token`, forge poll interval), org-wide forge accounts, every user's devices and checkouts, `/api/v1/export*` and `/api/v1/logs`. |
| `member` | Their own devices, checkouts, forge accounts, API tokens and notification settings; the org view of any repo they can see. |

At least one enabled admin must exist at all times: demoting, disabling
or deleting the last one is refused.

## Data model (migration `0008_users.sql`)

```sql
CREATE TABLE users (
    id                   INTEGER PRIMARY KEY,
    username             TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name         TEXT NOT NULL DEFAULT '',
    role                 TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    password_hash        TEXT NOT NULL DEFAULT '',   -- argon2id PHC string; '' = no password yet
    must_change_password INTEGER NOT NULL DEFAULT 0,
    share_with_org       INTEGER NOT NULL DEFAULT 1, -- appear in org views (see Visibility)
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

CREATE TABLE user_settings (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    k       TEXT NOT NULL,                -- ntfy_url, notify_min
    v       TEXT NOT NULL,
    PRIMARY KEY (user_id, k)
);

CREATE TABLE audit_log (
    id      INTEGER PRIMARY KEY,
    at      INTEGER NOT NULL,
    actor   INTEGER REFERENCES users(id) ON DELETE SET NULL,
    action  TEXT NOT NULL,                -- user.create, user.reset, user.role, device.revoke, login.fail ...
    target  TEXT NOT NULL DEFAULT '',     -- "user:3", "device:abc"
    ip      TEXT NOT NULL DEFAULT '',
    detail  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at DESC);

-- Owners. Existing rows belong to the first admin (id 1, created below).
ALTER TABLE sessions       ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE devices        ADD COLUMN user_id INTEGER REFERENCES users(id);
ALTER TABLE devices        ADD COLUMN private INTEGER NOT NULL DEFAULT 0; -- never in org views
ALTER TABLE enroll_codes   ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE api_tokens     ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE forge_accounts ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE; -- NULL = org-wide
ALTER TABLE attention_items ADD COLUMN user_id INTEGER;  -- owner of the subject; NULL = repo-level
CREATE INDEX devices_user ON devices(user_id);
```

Ownership of the rest follows from these: a checkout belongs to its
device's user, `repo_refs` and `checkout_events` to their checkout's.
**Repos stay shared.** A repo is an identity (remote URL, root commit),
not something a person owns, and it being shared is what lets two
people's checkouts of one project meet on one page. The merge logic in
`repos.go`/`forgejoin.go` doesn't change.

### Bootstrap and upgrade

On startup, if `users` is empty, `rtd` creates user 1, `admin`, role
`admin`, with the argon2id hash of `RT_ADMIN_PASSWORD` (or the generated
`admin-password` file, as today), then sets `user_id = 1` on every
existing device, session, enroll code, API token and forge account. A
single-user server keeps working exactly as before: one more field on the
login form, defaulting to `admin`.

After bootstrap, the database hash is the password. `RT_ADMIN_PASSWORD`
is no longer read, except by the recovery command:

```sh
docker exec rtd rtd admin reset-password admin   # prints a one-time reset link
docker exec rtd rtd admin list-users
```

That is the break-glass path for a locked-out admin; it needs shell
access to the container, which is the right bar.

## Passwords and sessions

- **Hashing:** argon2id (`golang.org/x/crypto/argon2`, the only new
  dependency), 64 MiB, 3 passes, 2 lanes, 16-byte salt, stored as a PHC
  string so parameters can be raised later and rehashed on next login.
  Sized for a NAS: check it stays under ~300 ms on the Synology.
- **Strength:** at least 12 characters for members and **16 for admins**;
  rejected if it contains the username or is in a bundled list of the
  10,000 most common passwords. No composition rules (no "one digit, one
  symbol"): length is what matters. A strength meter on the form is a
  nice-to-have, not a gate.
- **Login throttling:** per username and per IP, failures back off
  exponentially (1 s, 2 s, 4 s ... capped at 5 min), kept in memory. Every
  failure goes to the audit log. The existing fixed 500 ms delay stays for
  unknown usernames so they take as long as known ones.
- **Sessions:** `sessions.user_id` is set at login. Resetting a password,
  disabling a user or changing their role deletes all their sessions.
  Disabled users' device tokens stop working too (`deviceAuth` joins
  `users` and checks `disabled_at`); re-enabling restores them.
- **Admin re-auth:** destructive admin actions (reset, disable, delete,
  role change) ask for the admin's own password again if the session's
  last password entry is older than 15 minutes.
- **Later, optional:** TOTP for admins; login by Tailscale identity (the
  server already talks to tailscaled's LocalAPI, and `whois` on the
  peer address names the tailnet user).

## Admin page (`/admin`, admins only)

**Users list:** username, display name, role, devices (count, last seen),
last login, status (active / pending setup / must change password /
disabled).

**Create user:** username, display name, role. No password is typed in.
The server makes a **setup link** (`/setup/<token>`, valid 72 h, shown
once, like API tokens) that the admin passes on. Opening it asks the new
user to choose a password, then logs them in. Until then the user shows as
*pending setup*. Optionally the admin can also create an **enrollment code
for that user** from the same screen, so a new person gets "link + `rt
enroll` command" in one step.

**Per user:**

- **Reset password:** makes a reset link (`/reset/<token>`, valid 24 h,
  shown once), signs the user out everywhere. Choosing "set a temporary
  password" instead sets `must_change_password`, which forces a change at
  next login.
- **Disable / enable:** keeps everything, blocks login and the user's
  devices.
- **Delete:** asks what to do with the user's devices: move them to
  another user, or revoke them (their checkouts disappear). Their forge
  accounts and tokens are deleted with them.
- **Role:** admin / member.
- **Sessions:** sign out everywhere.
- **Devices:** the user's devices with revoke and move-to-user.

**Audit log:** the last 1,000 entries, filterable by user and action.

Every admin route uses a new `requireAdmin` wrapper. Admin pages are never
served to a read-only API token, even an admin's.

## Each user's own pages

`/account`: change password (current password required), display name,
notification settings (`ntfy_url`, `notify_min`, now per user), the
`share_with_org` switch, a list of their sessions with sign-out, and their
read-only API tokens (moved here from Settings). `/settings` stays, admin
only, for server-wide settings.

## Visibility

One function decides it, and every query goes through it:

```go
// visibleRepos returns the repo ids the user may see.
func (s *Server) visibleRepos(ctx context.Context, u *User) (ids []int64, all bool)
```

- **Admin:** everything (`all = true`).
- **Member:** a repo is visible if any of these hold:
  1. one of their devices has a checkout of it (live, offline or deleted);
  2. one of their forge accounts, or an org-wide forge account, lists it.

Within a visible repo:

| Thing | Member sees |
| --- | --- |
| Their own checkouts, devices, branches, history | everything, as today |
| Other people's checkouts of that repo | in the **org view** only, if that person has `share_with_org` on and the device isn't marked `private` |
| Other people's file paths, changed-file lists, `display_path` | never; the org view shows `name` only, whatever the owner's privacy level |
| Repo-level attention (remotes diverged, CI failing) | yes |
| Other people's checkout/device attention items | no |
| Other users' devices on `/devices`, `/agents` | no |

A repo only one person has ever checked out stays invisible to everyone
else (admins aside), so personal projects stay personal on a shared server.

**Decision to confirm before building:** `share_with_org` defaulting to
**on** makes the org view useful from day one; defaulting to off is
the privacy-first choice the rest of the app makes. This spec picks on,
with a clear switch on `/account` and a per-device `private` flag for a
personal laptop. Admins can see everything regardless; that should be
stated on the login page or `/account` so nobody is surprised.

### Where the filter goes

Every handler that reads checkouts, devices, repo_refs, attention items or
forge accounts gets the current user from the request context (set by
`requireLogin`/`requireRead`) and filters. The concrete list, from
`server.go`'s routes:

- `/` dashboard, `/repos/{id}` (404 if not visible, not 403, so ids don't
  leak), `/devices`, `/agents`, `/attention`, `/forges`, `/ui/events`;
- `POST /devices/*` and `/attention/{id}/dismiss`: may act only on the
  user's own rows (admins on any);
- `/api/v1/status`, `/api/v1/repos/{id}/explain`: filtered; for a member
  `status` drops other users' devices and job internals;
- `/api/v1/export`, `/api/v1/export/db`, `/api/v1/logs`: admin only. The
  export is the whole database; filtering it per user isn't worth the
  risk.

The SSE stream only sends `changed` and every page re-renders with the
viewer's filter, so the hub needs no change. Broadcasting to everyone
leaks only the timing of changes, which is acceptable.

**Guard against a missed filter:** a test that creates two members with
one repo each, then fetches every GET route as each member (session and
read token) and fails if the other member's device name, checkout name or
branch name appears anywhere in the body. New routes are picked up by
walking the mux, like the existing "GET never writes" test in
`debugaccess_test.go`.

## Ingest, forges, rules, notifications

- **Ingest:** unchanged protocol. The device token already identifies the
  device, and the device has a user. Agents need no update, no new flag
  and no re-enrollment.
- **Enrollment:** `POST /devices/enroll-code` records the creating user;
  `handleEnroll` gives the new device that user. Admins can create a code
  for any user.
- **Forge accounts:** members add their own (`user_id` = theirs); admins
  can add org-wide ones (`user_id` NULL), e.g. the Gitea instance
  everyone pushes to. Forge sync, host aliases and compare stay shared:
  a forge repo is a fact about the forge, not a person. Deleting a user's
  forge account removes only the forge repos no other account lists.
- **Webhooks and CI** (`/hooks/*`, `/v1/ci`): unchanged, server-wide
  secrets, admin-managed.
- **Rules:** thresholds stay server-wide. `syncAttention` sets
  `attention_items.user_id` from the subject: `checkout:` and `device:`
  items get the device's owner; `repo:` items stay NULL.
- **Notifications:** `notify` groups new items by recipient. A user's own
  items go to their `ntfy_url`; a repo-level item goes to every user who
  can see that repo and has notifications on. Admins aren't sent other
  people's items unless they opt in (`notify_all`, admin-only setting).

## Organization view of a repo

A new section on `/repos/{id}`, **People**, above the existing per-device
lists. Shown when the repo has checkouts from two or more users the
viewer may see (otherwise the page looks as it does now).

One row per (person, checkout), grouped by person:

| Person | Device | Branch | Based on | Status | Last activity |
| --- | --- | --- | --- | --- | --- |
| alice | laptop | `feat/login` | `main` @ `a1b2c3d`, 4 behind | 2 unpushed, dirty | 3 h ago |
| alice | laptop (worktree, claude) | `fix/typo` | `main` @ `9f8e7d6`, up to date | landed | 1 d ago |
| bob | desktop | `main` | | in sync | 10 min ago |
| bob | nas-ci | `feat/login` | `main` @ `a1b2c3d`, 4 behind | diverged from alice's `feat/login` | 2 d ago |

Plus, above the table:

- **Branches in play:** every branch name that is checked out or exists
  only locally, with who has it. Two people on the same branch name
  with different tips get a "diverged" badge, and the people involved.
- **Default branch:** each person's distance from the forge tip of the
  default branch (behind / ahead), so "who's working on stale main" is one
  glance.
- A filter: everyone / only people with unpushed work / only active in
  the last 7 days.

Everything here is already reported except **"Based on"** (the branch
point). That needs a small, backwards-compatible protocol addition:

```go
// proto.Branch
// Base is where this branch left the default branch: the merge-base of
// the branch and the remote-tracking default branch (origin/HEAD, else
// origin/main, origin/master), and how many commits the default branch
// has gained since. Empty when the branch is the default branch, or no
// remote-tracking default branch exists.
Base *BranchBase `json:"base,omitempty"`

type BranchBase struct {
    Branch string `json:"branch"` // "main"
    OID    string `json:"oid"`    // merge-base commit
    Behind int    `json:"behind"` // default-branch commits since OID
}
```

The agent computes it with one `git merge-base` and one `git rev-list
--count` per local branch, only when the branch tip or the
remote-tracking default branch moved (cache keyed by both OIDs in the
agent DB), so idle cost stays zero. Old agents simply don't send it and
the column shows "–". When the server knows the forge's default-branch tip
and it's newer than the device's last fetch, it recomputes `Behind`
through the existing compare cache instead of trusting the device.

The org view never shows file paths or changed-file lists of other
people, even if their privacy level sends them; counts only.

## Read-only API tokens

Tokens belong to a user and see what that user sees. An admin's token sees
everything a GET can (as today), except `/admin*`. `scripts/rt-debug.sh`
and [debug-access.md](debug-access.md) keep working for an admin token.
The token list moves to `/account`; admins also see every token on
`/admin` with revoke.

## Security checklist

- [ ] `requireAdmin` on every `/admin*` route and admin-only API; test that
      a member session and a member token get 404 there.
- [ ] Visibility test across every GET route (above).
- [ ] Every POST that takes an id checks ownership (devices, attention,
      forges, tokens); test each with another user's id.
- [ ] Setup and reset tokens: 32 random bytes, hash stored, single use,
      expire, invalidated when another is issued for the same user.
- [ ] Usernames: `[a-z0-9._-]{2,32}`, case-insensitive unique, never
      rendered unescaped (templates already escape).
- [ ] Last-admin guard on demote, disable and delete.
- [ ] Password change and reset delete the user's sessions; role change too.
- [ ] Disabled users' devices get 401 on ingest; the agent already backs
      off on 401.
- [ ] `export/db` stays admin only and also scrubs `users.password_hash`
      and `user_tokens`.
- [ ] Audit log entries for every admin action and every failed login.

## Phases

Each phase ships on its own and is testable alone.

1. **Users and login.** Migration `0008`, bootstrap from
   `RT_ADMIN_PASSWORD`, argon2id, username on the login form, `sessions.user_id`,
   `/account` with password change, `rtd admin reset-password`. A
   single-user server behaves as before. *Test: upgrade a copy of the live
   database (`/api/v1/export/db`) and log in.*
2. **Admin page.** Create user with setup link, reset link, temporary
   password, disable, delete, roles, last-admin guard, audit log, login
   throttling. Still no data scoping: every user sees everything, so
   this is only for the admin to try out. *Test: create a second user,
   go through setup and reset in a private window.*
3. **Ownership and scoping.** `user_id` on devices, enroll codes, tokens,
   forge accounts, attention items; `visibleRepos`; filtering on every
   route; per-user notification settings; the cross-user visibility test.
   This is the big, risky phase. *Test: the two-agent setup below.*
4. **Org view.** The People section, branches in play, default-branch
   distance. Works with existing data, without "Based on". *Test: two
   agents, two clones, different branches.*
5. **Branch points.** `proto.Branch.Base`, agent computation with caching,
   server-side `Behind` refresh. *Test: fixture repos in
   `internal/fixtures`, plus the two-agent setup.*
6. **Later.** TOTP for admins, Tailscale identity login,
   share-with-org per repo instead of per user.

## Testing without a team

Nothing here needs a second person or a real team project. The agent
already keeps all its state under `RT_HOME`, so one machine can run
several agents, each enrolled as a different user:

```sh
# server, local build, throwaway data
RT_DATA=/tmp/rt-srv RT_OFFLINE=1 go run ./cmd/rtd

# in the UI: create users alice and bob, an enrollment code for each
git clone <any repo you have> /tmp/alice/proj
git clone <the same repo>     /tmp/bob/proj
git -C /tmp/alice/proj switch -c feat/login
git -C /tmp/bob/proj   switch -c feat/search && touch /tmp/bob/proj/x

RT_HOME=/tmp/rt-alice rt enroll http://localhost:8080 AAAA-AAAA
RT_HOME=/tmp/rt-alice rt add /tmp/alice -y
RT_HOME=/tmp/rt-alice rt daemon &
RT_HOME=/tmp/rt-bob   rt enroll http://localhost:8080 BBBB-BBBB
RT_HOME=/tmp/rt-bob   rt add /tmp/bob -y
RT_HOME=/tmp/rt-bob   rt daemon &
```

Then log in as each user in a separate browser profile: alice sees only
her checkout, bob only his, and both see each other on the repo's People
section. A third clone that only alice has checks that personal repos
stay hidden from bob. This is worth turning into `scripts/multiuser-demo.sh`
in phase 3, and the same setup, minus the real daemons, belongs in
`e2e_test.go`, which already drives a server with simulated devices.

## Open decisions

1. `share_with_org` default: on (useful) or off (private by default)?
2. Should members see org-wide forge repos nobody has checked out (the full
   inventory), or only repos they have touched?
3. Can a member move their own device to another user (e.g. handing over
   a machine), or only admins?
4. Keep `RT_ADMIN_PASSWORD` as a permanent override (always resets user 1
   on startup) or bootstrap-only as specified? Bootstrap-only avoids a
   stale env var silently undoing a password change.
