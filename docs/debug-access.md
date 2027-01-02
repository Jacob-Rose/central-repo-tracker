# Read-only debug access

A read-only API token lets a coding agent, or any script, ask the live
server about your repos (what is uncommitted or unpushed, and where) and
inspect the server itself over its HTTP port: the pages, the data behind them as JSON, recent
logs and job status, and a sanitized copy of the database to replay on a
local build. It needs no SSH, no NAS shell and no admin password, and it
can't change anything.

## Create and revoke a token

1. Sign in, open **Account** (your name, top right), and find **Read-only access**.
2. Give the token a name (who or what it is for, e.g. `claude debugging`)
   and an expiry: 1, 7 or 30 days (the default), or never.
3. **Create token**. The token (`stray_r_…`) is shown **once**. Copy it then:
   only its SHA-256 hash is stored.
4. Hand it to the agent through a **secret prompt** (a secret input, an
   environment variable or a file), **never by pasting it in chat**.
   To reuse it, keep it outside every checkout in
   `~/.config/stray/debug-token` (`chmod 600`), with the server's
   address in `debug-url` next to it. `scripts/stray-debug.sh` reads both, from
   any worktree. Each machine needs its own copy.
5. When the work is done, press **Revoke**. It stops working on the next
   request: validity isn't cached.

The list shows each token's creation and expiry times, and when and from
which IP address it was last used (updated at most once a minute). Every
request made with a token is logged as `api token used` with the token id,
method and path. The token itself is never logged.

## What a token can and can't do

A token sees what its owner sees ([multi-user.md](multi-user.md)). This page
describes an **admin's** token. A member's gets `404` for `/settings`,
`/api/v1/export*` and `/api/v1/logs`, and only their own devices, copies and
forges elsewhere. No token opens `/account` or `/admin`.

It **can** `GET`/`HEAD`:

- every UI page: `/`, `/repos/{slug}`, `/devices`, `/agents`, `/attention`,
  `/forges`, `/settings` and the `/ui/events` stream, as the same HTML the
  admin sees;
- the commit graph fragment the repo page loads as it scrolls,
  `/repos/{slug}/graph?graph_rows=N`;
- older days of the repo page's history, `/repos/{slug}/history?before=<unix>`;
- the JSON endpoints below.

It **can't**:

- make any other request. A `POST`, `PUT`, `DELETE` or `PATCH` carrying a
  read token gets `403`, whatever the route, even alongside a session
  cookie. The admin routes only take a session anyway;
- see secrets. No response contains forge tokens (`token_enc`), sessions,
  enroll codes, API token hashes, device token hashes, the secret key,
  passwords or their hashes, setup and reset links, `webhook_secret`, `ci_token` or the ntfy topic URL. On the
  settings page and in `/api/v1/status` these show as `set` or `not set`/`""`.
  The devices page never shows enroll codes to a token;
- change state. GET handlers never write; a test checks the database is
  unchanged after every GET route (only the token's last-used time moves).
  So a token's view of a commit graph shows only forge history the server
  has already cached; it never reads more from the forge.

A missing, wrong, expired or revoked token gets `401` with a JSON body on
`/api/*` and on any page `GET` that sent a bearer token. A browser with no
session is still redirected to `/login`. All responses carry
`Cache-Control: no-store`.

## Endpoints: your repos

All `GET`, behind a session **or** `Authorization: Bearer stray_r_…`. Times are
unix seconds, and `now` in each answer is the server's clock. A token sees its
owner's copies, and an admin's sees everyone's; copies other members only
share with its owner aren't included.

| Endpoint | What |
| --- | --- |
| `/api/v1/repos` | A row per project: id, name, slug, default branch, remotes, forge repos, the devices that have it, counts (copies, dirty, unpushed, active, open pull requests, issues, attention items), last commit and activity. Filters: `q=` (part of the name), `remote=` (a git URL in any form), `archived=1` to include those. |
| `/api/v1/repos/{id}` | One project, by id or slug: the same row, its `checkouts` as below with changed files and unpushed commits, every local branch per device, branches its remotes disagree on, open pull requests and issues, attention items and CI. `deleted=1` adds copies that are gone. |
| `/api/v1/checkouts` | A row per copy and worktree: project, device, path, branch, upstream, comparison with each forge, change counts, stashes, a merge or rebase in progress, unpushed branches, agent, last activity. Filters: `repo=` (id or slug), `remote=`, `device=` (name or id), `dirty=`, `unpushed=` and `active=` (`1`, or `0` for the rest), `agent=` (a tool, or `any`), `deleted=1`, `files=1` for the changed files. |
| `/api/v1/attention` | Open attention items, worst first, with the suggested fix in `hint`. `repo=`, `resolved=1` and `dismissed=1` to add those, `limit=`. |
| `/api/v1/activity` | What changed in any copy, newest first, for the last day. `since=` (unix seconds, or `90m`, `24h`, `7d`), `repo=`, `device=`, `limit=`. |

An unknown parameter is `400`, and an unknown project or device `404`, so a
misspelled filter never looks like an empty (or full) answer. `more: true`
means `limit` (500, at most 5,000) cut the list off.

Reading a copy's row:

- **It is as old as `observed_at`.** `device_stale: true` means the device
  hasn't been heard from lately: `dirty: false` there says how it was, not
  how it is.
- `unpushed` lists branches with commits on no remote, as of the device's last
  fetch or push, each under the copy that has it checked out, else under the
  main one. `reason` is `ahead` (of its upstream), `never_pushed` or
  `upstream_gone`; `ahead` is `null` when the number isn't known. A branch
  whose commits are all on the default branch, or whose pull request was merged
  at that commit, isn't listed. Commits on a detached HEAD aren't noticed.
  `commits` (one project only) come from the newest 150 a device sends, so
  older ones can be missing from it: go by `ahead`.
- `active` means used within the last 2 hours.
- File names and commit messages are only there for copies with
  [privacy](sync-design.md) `paths` or `stats`: `privacy` says which. With
  `meta`, the default of older agents, there are counts and commit ids only.

```sh
# Before starting work: is anyone else in this project?
scripts/stray-debug.sh checkouts "remote=$(git remote get-url origin)" active=1
```

## Endpoints: the server

| Endpoint | What |
| --- | --- |
| `/api/v1/status` | Version, commit, uptime, Go version, offline mode; DB size, applied migrations, row count per table; every setting with its value and source (`default`/`db`/`env`; secrets masked); background jobs (rules, forge poll per account, compare with the budget used last run, backup, attention notify) with last start, duration, error and next due; forge accounts with their host aliases (no tokens); devices; number of open UI streams. |
| `/api/v1/export[?repo=<id>]` | Every table except `sessions`, `enroll_codes`, `api_tokens`, `user_tokens` and `user_settings`, as JSON. New tables appear without code changes. `checkouts.state` and `repo_refs.branches`/`remotes` are parsed. `checkout_events` covers the last 30 days. `attention_items` has open items plus items resolved in the last 30 days. `checkout_history` gives counts per checkout and level only. Secrets are masked. `?repo=` keeps only rows linked to that repo. |
| `/api/v1/repos/{id}/explain` | `{id}` is the repo id or its URL slug (`/repos/<slug>`). Why a repo looks the way it does: its identities (remote URLs, root commits); its checkouts per device with each one's remotes as reported (normalized), their canonical key after host aliases and case folding, the forge repo they resolve to, and which repo owns each URL identity; its forge repos; its open attention items; and its merge history. For an id that was merged away, `404` with `merged_into`. |
| `/api/v1/logs?since=<unix>&level=<debug\|info\|warn\|error>&limit=<n>` | The newest log records (up to 5,000 are kept in memory), with time, level, message and attributes. The generated admin password is redacted from this copy. |
| `/api/v1/export/db` | A sanitized SQLite copy (`stray-sanitized-<date>.db`): made with `VACUUM INTO`, then sessions, enroll codes, API tokens, setup links and users' notification settings deleted, password hashes emptied, device token hashes replaced by `scrubbed-<id>`, forge tokens emptied and secret settings blanked, then `VACUUM`ed again so deleted pages are gone from the file. |

### Merge log

Since migration `0006`, every automatic repo merge is recorded in
`repo_merges` with a reason (`remote_url`, `root_commit+name`, `history` or
`forge_mirror`) and the URL, root commit or checkout that matched. This
answers "why are these two projects one repo?" after the fact. Merges from
before the migration aren't recorded.

## Helper script

`scripts/stray-debug.sh` wraps the endpoints. It reads `STRAY_URL` and
`STRAY_READ_TOKEN` from the environment, or else from `debug-url` and
`debug-token` in `~/.config/stray/`, and passes the token to curl on stdin,
so it doesn't show in the process list. Output goes to `./debug/`, which
git ignores.

```sh
export STRAY_URL=https://repos.example.lan   # both optional with the files above
export STRAY_READ_TOKEN=…          # from a secret prompt, not chat

scripts/stray-debug.sh repos             # every project
scripts/stray-debug.sh repo <id|slug>    # one of them, in full
scripts/stray-debug.sh checkouts unpushed=1 device=laptop
scripts/stray-debug.sh attention
scripts/stray-debug.sh activity since=7d
scripts/stray-debug.sh status            # pretty-printed status
scripts/stray-debug.sh export [repo-id]  # → debug/export-<ts>.json
scripts/stray-debug.sh explain <repo-id>
scripts/stray-debug.sh logs [since]      # LEVEL=warn LIMIT=200 to narrow
scripts/stray-debug.sh pull-db           # → debug/stray.db
scripts/stray-debug.sh replay            # serve a copy on 127.0.0.1:18080
```

## Replay: check a branch against real data

```sh
scripts/stray-debug.sh pull-db
git switch my-feature-branch
scripts/stray-debug.sh replay
```

`replay` copies `debug/stray.db` to `debug/replay/stray.db`, builds this
checkout's `strayd` and runs it with:

- `STRAY_DATA=./debug/replay`
- `STRAY_LISTEN=127.0.0.1:18080`
- `STRAY_OFFLINE=1`
- `STRAY_ADMIN_PASSWORD=local`

The branch's new migrations apply on top of the real data, which is the
point: you see what the change does to the real state before it ships.
Sign in at <http://127.0.0.1:18080> as `admin` with password `local`.

`STRAY_OFFLINE=1` makes no forge API calls: no polls, syncs or compares, and
pages use the cached forge data in the copy. It also sends no
notifications and writes no daily backups. Forge tokens aren't in the copy
anyway, so a sync couldn't authenticate.

## After a release

1. Merge, then `make release V=…`. The NAS picks up `:stable` (or run
   `deploy/nas-update.sh`).
2. In Settings, create a token named for the agent, expiring in 7–30 days.
3. Give it to the agent through a secret prompt.
4. Revoke it when done.
