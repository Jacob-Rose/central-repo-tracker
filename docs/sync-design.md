# Working-tree state: how it's collected and synced

This is the technical design behind §3 and §3a of [PLAN.md](../PLAN.md). It covers how
the agent works out the state of each checkout and how that state reliably reaches the
server.

## Pipeline overview

```
 trigger ──▶ collect ──▶ privacy filter ──▶ normalize + hash ──▶ local state DB ──▶ outbox ──▶ server ingest
 (fs event,   (git CLI,    (drop paths/      (canonical JSON,     (dirty_since,      (coalesced,   (upsert by seq,
  mount/wake,  read-only)   deny list)        SHA-256)             last hash)         batched)      events, rules)
  hint)                                                                               ▲      │
                                                                     reconcile (anti-entropy, every N min)
```

Three rules hold throughout:
1. **Every unit is a full snapshot of one checkout, never a delta.** Snapshots are small
   (a few KB at `meta` level). A lost, duplicated or reordered message can't corrupt
   state, because the newest snapshot simply wins.
2. **The privacy filter runs before anything is written to disk or the network.** The
   outbox only ever holds already-filtered data.
3. **The agent never writes to a repo**, including the index (see `--no-optional-locks`).

---

## 1. Triggers: event-driven, scoped to each checkout, no polling

Goal: **the agent sleeps in the kernel (`epoll`/`kqueue`/IOCP) at 0% CPU until a file in
a tracked project changes, and then runs `git status` for that one checkout only.**
Timers only exist as an optional safety net.

### Two kinds of watch per checkout

**A. Git metadata watches (always on, about 5–20 per repo)**
Directories watched (not individual files, because git writes `index.lock` and then
renames it over `index`):
- the worktree's git dir: `HEAD`, `index`, `MERGE_HEAD`, `rebase-*`, `logs/HEAD`
- the common git dir: `packed-refs`, `refs/heads/**` (nested dirs for `claude/…`),
  `refs/stash`, `worktrees/`, `worktrees/<name>/`
- **never** `objects/`, which is huge and noisy and tells us nothing that the ref and
  index changes don't

Events handled: `IN_MOVED_TO` / `IN_CLOSE_WRITE` / `IN_CREATE` / `IN_DELETE` on those
names. These catch commit, stage, unstage, checkout, branch create/delete, push (the
upstream ref moves), stash, worktree add/remove, and rebase start/end.

**B. Working-tree watches (for edits that don't touch `.git`)**
- Recursive watches on the working tree, **but only on directories git doesn't ignore**.
  At startup the agent lists the ignored dirs
  (`git ls-files --others --ignored --exclude-standard --directory`) and skips them.
  So `node_modules/`, `target/`, `dist/`, `.venv/` and the like get no watch at all, and
  a build that writes 10k files produces no events.
- New directories (`IN_CREATE` + `IN_ISDIR`) get checked against the ignore rules and
  watched if they're tracked. A change to `.gitignore` itself triggers a re-evaluation.
- Events on ignored *files* inside watched dirs (`*.log`, editor swap files like
  `.*.swp`, `*~`, `4913`) are dropped in-process by a gitignore matcher before they
  reach the queue.

### Git-native signals: what git itself offers (tested on git 2.56.1)

**1. Config-based hooks: a push channel for git *operations*.**
Recent git lets hooks be defined in config (`hook.<name>.event` / `hook.<name>.command`)
instead of only in `.git/hooks`. Defined once in `~/.gitconfig`, they fire in **every
repo** without touching any repo. They also **run alongside** traditional and
husky/lefthook hooks (the hooks-dir hook runs last), so nothing gets clobbered. The
old `core.hooksPath` trick did clobber them.

Tested and confirmed:

| Operation | Hook events seen |
|---|---|
| `git add` | `post-index-change` |
| commit | `post-index-change`, `reference-transaction` (refs/heads/…), `post-commit` |
| checkout / switch branch | `post-index-change`, `reference-transaction`, `post-checkout` |
| stash / stash pop | `post-index-change`, `reference-transaction` (refs/stash) |
| `worktree add` | `reference-transaction`, `post-checkout` |
| reset | `post-index-change`, `reference-transaction` |
| push | `pre-push`, then `reference-transaction` on `refs/remotes/…` (there is no post-push hook; this works as one) |
| `git status` | nothing |
| **plain file edit (no git command)** | **nothing** |

How the agent uses them:
- The hook command is a tiny static binary, `rt-hook <event>`. It drains stdin and sends
  one datagram `{event, git_dir, worktree, ppid chain}` to the agent's unix socket
  (named pipe on Windows) **without blocking**, then **always exits 0**. It costs about
  1 ms. If the agent isn't running, the datagram is dropped and git never notices.
- **`reference-transaction` can abort git operations if a hook fails in the
  `preparing`/`prepared` phase**, so `rt-hook` acts only on `committed` and must never
  return non-zero. It also ignores `AUTO_MERGE` and `ORIG_HEAD` noise. Even so, one
  commit fires 8–10 hook invocations. Option: subscribe to only `post-index-change`,
  `post-commit`, `post-checkout`, `post-merge` and `post-rewrite`, plus
  `reference-transaction` filtered to `refs/remotes/*` for push.
- **Attribution bonus:** the hook runs inside the process that called git, so walking
  the parent-process chain (`git` → `claude` / `codex` / `node …`) tells us *which agent
  or tool* ran the operation. That's a strong signal for §3a, and only the process name
  is recorded.

Limits, and why the `.git` watches stay:
- Tools that use libgit2, JGit or go-git instead of the git CLI (some GUIs and IDE
  integrations) **don't run hooks**. Neither do edits made by hand inside `.git`.
- A git version older than config-hook support would need a fallback, and the agent
  must not write into `.git/hooks`.
- So hooks are an **optional fast path with attribution**, enabled by `stray hooks install`
  (one include line in `~/.gitconfig`). The `.git` metadata watches (about 10 per repo)
  remain the safety net that catches everything.

**2. fsmonitor (`git fsmonitor--daemon`, which now runs on Linux too).**
It's git's own watcher, but **pull-based, one daemon per repo**: git asks it "what
changed since token X?" during `status`. It never notifies outside processes, and it
watches the whole tree, including ignored dirs. So it **can't replace our watcher**.
It's still useful as an *accelerator*: on very large repos the agent can run its own
status calls with `-c core.fsmonitor=true`, without writing to the repo's config, so
each status run is near-instant. Off by default, because it starts an extra daemon per
repo.

**Result:** git can tell us about **git operations** (hooks), but **nothing in git sees
a plain file save**. Catching "edited but never staged" still needs the OS watcher.

### Prior art: how VS Code does it (from memory of its source, not re-checked)
VS Code's live SCM view is built the same way as this design:
1. **Watcher**: `@parcel/watcher` in a separate process. That's inotify, FSEvents or
   ReadDirectoryChangesW, depending on the OS. It watches the workspace recursively,
   minus `files.watcherExclude` (`.git/objects`, `node_modules/*/**`, …). On Linux this
   is the source of its "unable to watch for file changes in this large workspace"
   warning: the inotify limit again.
2. **Git extension**: filters those events (it drops `*.lock` files and
   `.git/objects`), debounces about 1 s, waits until the window is idle and focused,
   then runs a **full `git status -z -uall`**, capped by `git.statusLimit`.
3. **The deltas come from git itself, not VS Code.** The index stores each file's stat
   info (mtime, size, inode). `status` only re-hashes files whose stat changed, and the
   untracked cache skips directories that haven't changed. So a full status is cheap,
   and "changed outside VS Code" works for free, because a change is a change on disk.
4. The gutter diff in an open file is separate: the editor compares the buffer to
   `HEAD:file`.

What this design does differently: it watches **many repos, not one open workspace**.
So it skips gitignored dirs entirely instead of a fixed exclude list, it can't wait for
window focus (it uses debounce plus a max-wait instead), and it needs the LRU budget.
`@parcel/watcher` also has a snapshot API (`writeSnapshot` / `getEventsSince`) for
"what changed while I wasn't running". The `state_hash` compare on startup covers the
same need in a simpler way.

### Per-OS backends (behind one `Watcher` interface)
| OS | Mechanism | Notes |
|---|---|---|
| Linux | **inotify** | One watch per directory, not recursive. Budget: `fs.inotify.max_user_watches` |
| macOS | **FSEvents** | Natively recursive, one stream per root, the kernel coalesces events. Essentially free |
| Windows | **ReadDirectoryChangesW** (`bWatchSubtree=TRUE`) | Recursive, one handle per root |
| Network FS (NFS/SMB/sshfs), WSL `/mnt/c` | Detected with `statfs` | Remote changes produce no events, so **only these roots** fall back to polling |

On macOS and Windows the agent can also turn on git's built-in fsmonitor
(`-c core.fsmonitor=true`) for its own `status` calls, which makes each status run
nearly instant on big repos. Linux has no built-in fsmonitor daemon, so the agent's own
watcher does that job there.

### inotify budget (Linux)
Each watch costs about 1 KB of kernel memory. Measured on the dev machine (CachyOS
7.3, BRIDGE is `ntfs3`): `max_user_watches = 524288`, about 240 in use. The whole
`_REPOS_` tree has 27,775 dirs, but only **about 12,700 after skipping the usual
ignored dirs**, which is roughly 2.4% of the budget. Viable.
- The agent reads the limit and uses at most 25%, leaving room for IDEs, which use a lot
  of inotify watches too.
- If over budget, watches get tiered: every repo **always** keeps its git metadata
  watches (A). Working-tree watches (B) go to the repos with the most recent activity,
  and the least recently active repos are evicted first (LRU). An evicted repo still
  catches its next commit or stage instantly. Only plain edits can wait until the next
  metadata event or a backstop scan.
- An optional **fanotify** backend (one filesystem-wide mark, no per-dir watches, no
  limit) needs `CAP_SYS_ADMIN`, so it would be a separate small root helper. Off by
  default. Filesystem support (e.g. `ntfs3`) needs testing first.

### From event to `git status`
```
kernel event ─▶ path → checkout lookup (prefix trie over watched roots)
             ─▶ ignore filter (drop ignored paths)
             ─▶ per-checkout debounce: wait for 2 s of quiet, max 30 s total
             ─▶ work queue (keyed by checkout; already queued = no-op)
             ─▶ worker pool (2–4) runs collect for THAT checkout only
```
- Metadata events run a full collect: status + refs.
- Working-tree-only events run status only. On very large repos, if the changed set is
  small, `git status … -- <changed paths>` (a pathspec) is used and merged into the
  cached state. A full status runs once things go quiet.
- A save storm (formatter, `git checkout` of 2k files, an agent rewriting a module)
  still produces **one** status run per debounce window.

### What's left that isn't an event
| Thing | Why | Cost |
|---|---|---|
| Startup / resume-from-sleep / mount / network-change | Changes may have happened while the agent wasn't watching (e.g. BRIDGE was plugged into another computer) | One status per checkout, then back to idle |
| `IN_Q_OVERFLOW` or watch-add failure | Events were lost | Rescan the affected checkouts once |
| Clone, worktree or repo added, moved or removed | Which checkouts exist changed | Discovery, then watches and a status for the affected checkouts only |
| Backstop scan | Paranoia against missed events | **Optional**, default every 12 h, only on AC power |
| Polling | Network FS roots only | Scoped to those roots |
| Heartbeat | Server liveness | A tiny network request every few minutes, piggybacked on uploads when possible. No disk scans |
| "Dirty for > N days" alerts | Time-based | Computed **on the server** from `dirty_since`. The agent does nothing |

### Server hint
`GET /v1/agent/events` is an outbound long-poll/SSE that only ever carries "rescan X".
It's a blocking socket, so it costs no CPU while idle.

All triggers feed one **work queue keyed by checkout**. If a checkout is already queued,
another trigger is a no-op, so 50 events in a burst produce one collection.

---

## 2. Collect (all read-only)

Every command runs with `GIT_OPTIONAL_LOCKS=0` / `--no-optional-locks`. Then the
tracker **never takes `index.lock`** and can't collide with you or an agent running git
at the same moment. Each command also has a timeout (30 s), and a failure becomes an
`error` state instead of a crash.

The one exception never touches the repo either. In a fresh clone or worktree, git reads
every file on each `status` until something writes the refreshed index back, which the
agent won't do. So after a slow `status` the daemon copies the index into its own state
folder and lets git refresh *that* (`GIT_INDEX_FILE`), until the real index changes.

**Once per worktree:**
```sh
git status --porcelain=v2 -z --branch --show-stash --untracked-files=all
```
The parser takes everything from this one call:
- `# branch.oid`, `# branch.head` (detached or unborn), `# branch.upstream`, `# branch.ab +N -M`
- `# stash N`
- Entry lines `1` (changed), `2` (rename/copy), `u` (unmerged), `?` (untracked). The XY
  codes split each into **staged** (X) and **unstaged** (Y), and the `<sub>` field gives
  submodule state.

In-progress operations come from checking whether these exist in that worktree's git
dir: `MERGE_HEAD`, `rebase-merge/`, `rebase-apply/`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`,
`BISECT_LOG`.

The diffstat is collected **only if the privacy level is `stats`**:
```sh
git diff --numstat -z            # unstaged
git diff --cached --numstat -z   # staged
```

**Once per repo** (the common git dir, shared by all its worktrees):
```sh
git for-each-ref -z --format='%(refname)%00%(objectname)%00%(upstream)%00%(upstream:track)%00%(committerdate:unix)' refs/heads
git stash list -z --format='%H%x00%ct'
git worktree list --porcelain -z
git rev-list --max-parents=0 HEAD     # root commits, cached forever (they never change)
git remote -v                         # normalized server-side into forge identities
```

**Local-only extras**, never sent raw: the `mtime` of each dirty path, used for
`dirty_since` and last activity (§4).

**Limits:** if the untracked list is huge (an unignored `node_modules`, say), keep the
counts exact but cap the path list at 500 entries and set `truncated: true`.

---

## 3. Privacy filter

This runs on the agent, on the parsed structure, before anything else sees it.

| Level | Kept |
|---|---|
| `off` | Checkout is dropped completely. The server never learns it exists |
| `meta` | Branch, SHAs, upstream, ahead/behind, counts per category, stash count/age, op-in-progress, timestamps; the newest 150 commits' SHAs, parents and times (the repo page's commit graph) |
| `paths` | + path and XY status per file; + those commits' subject lines |
| `stats` | + per-file `+added/-deleted` |

- **Deny list** (`.env*`, `*.pem`, `*.key`, `id_*`, `secrets.*`, plus your own): those
  paths are removed even at `paths`/`stats`. They're counted only in a `redacted: N`
  field, so you still know something is dirty.
- **Optional path hashing:** HMAC-SHA256 with a key that **all your agents share but the
  server never gets** (distributed at enrollment, shown as a QR code or code). The server
  can still tell "the same file is dirty on two machines" without ever seeing the name.
- The default is `paths`. It was `meta` once: an agent from then moves its `meta` roots
  to `paths` the first time it runs a newer version. Per-repo levels (`stray privacy`)
  and `.repo-tracker.yml` are kept.
- The level is resolved per checkout from: root config → repo config →
  `.repo-tracker.yml`. The committed file can only *lower* the level.

---

## 4. Normalize, fingerprint, and local state

### Snapshot shape (schema v1, `meta` level)
```json
{
  "schema": 1,
  "checkout_key": "c_7f3a…",
  "kind": "linked-worktree",
  "parent_key": "c_19bd…",
  "repo_hints": { "root_commits": ["a1b2…"], "remotes": ["github.com/jake/foo", "git.home/jake/foo"] },
  "head": { "branch": "claude/fix-login", "oid": "9c1e…", "detached": false, "unborn": false },
  "upstream": { "ref": "origin/claude/fix-login", "ahead": 2, "behind": 0 },
  "counts": { "staged": 1, "unstaged": 4, "untracked": 2, "conflicted": 0, "redacted": 1 },
  "op": null,
  "stash": { "count": 1, "oldest_at": 1765400000 },
  "worktree": { "locked": false, "prunable": false, "ephemeral": false, "created_at": 1765600000 },
  "agent": { "tool": "claude-code", "confidence": "high", "source": "marker" },
  "dirty_since": 1765650000,
  "last_activity": 1765700000,
  "observed_at": 1765701234
}
```
Branch lists are sent **per repo** (from the main checkout) as a separate
`repo_refs` snapshot, not repeated for every worktree. Agents from v0.3.4 on
always include `graph` (`[]` for a repo with no commits), so the server can
tell a graph it never received from an empty one.

The repo page draws the newest commits first and loads older ones as the
graph scrolls to its old end (60 rows at a time, up to 1,200). Past the 150
commits a device sends, and for repos no device has, the server reads the
default branch's history from a GitHub, Gitea or GitLab copy, a few pages at
a time, and caches it (`forge_commits`, `forge_history`), back to that branch's
first commit. A new tip is read only down to what's cached, and until it is,
the history of the last tip read is shown. A forge's short page isn't taken
for the end of its history (Gitea sends at most 50 by default): only a commit
with no parents is.

The page's **Squashed** button (the `graphSquash` cookie) folds each straight
run of commits into one point, leaving merges, splits, refs, uncommitted
changes and the pushed/unpushed boundary. It only changes the drawing.
Hovering the point lists its commits. `graph_rows` still counts commits.

The default branch keeps the first lane and color. A squash- or rebase-merged
branch has no link to the default branch in git, so the server asks the forge
which commit each merged pull request landed as (`forge_merges`, read after a
push and on pull request webhooks) and draws that as a dashed line. It can only
do so while some copy still has the branch's commits.

### Checkout identity
- `checkout_key` is a random ID created the first time the agent sees a path and kept in
  the agent DB (path → key). It stays stable across restarts and never reveals the path.
- On a removable volume the mapping is keyed by `(volume_uuid, path relative to volume
  root)`, read from the `.repo-tracker-volume` marker. So the BRIDGE drive's checkouts
  keep the same keys when it comes back, wherever it's mounted.
- One folder can be reported by several devices: both systems of a dual boot, or a drive
  that moves between computers. Snapshots of checkouts on a marked drive carry a
  `shared_key`, a hash of the volume's random ID and the path on it, which is the same from
  every device. Each device keeps its own row; when reading, the server combines the rows
  of one user's devices into one copy and **the newest report wins**, so work committed from one system clears the
  other's notices. A folder deleted from the drive (`gone`) is gone for all of them; one
  that a device just stopped tracking isn't. When a device reconnects, reconcile asks it to
  look again at copies another device has reported differently. Worktrees outside the drive
  belong to the system that has them, listed under the shared copy. Their branches are in
  the shared `.git`, though, which either system reports: the newest report of a branch's
  tip and upstream (`repo_refs`) goes for the worktrees on it too, so pushing it from one
  system clears the other's notice. Their uncommitted files stay as last seen by the system
  that has them.
- Every checkout is its own: a main checkout, its linked worktrees and other clones of
  the same history on the same machine each get a key, and nothing is ever matched across
  paths. A folder that's moved is a deletion at the old path and a new checkout at the new
  one.
- A checkout that's gone from disk is tombstoned `deleted` and forgotten. A root whose
  folder is missing is **offline** only if it may be on a disconnected drive (a marked
  volume whose marker isn't there, or under `/media`, `/run/media`, `/mnt`, `/Volumes`, a
  non-system drive letter); otherwise it was deleted or moved, and its checkouts are
  tombstoned `deleted` (`stray add` drops such roots). Checkouts no root reaches any more
  (`stray roots remove`) and ones whose privacy is turned `off` after being reported are
  withdrawn the same way.
- A linked worktree deleted with unfinished work is `landed` if the default branch has that
  work: every dirty file with exactly the content it last had, and every unpushed commit.
  Names and times don't count. To tell, the agent keeps the git blob ID of each dirty file
  of a linked worktree while it is dirty (up to 500 files and 50 MB; past that, or if a file
  can't be vouched for, it isn't `landed`). What hasn't landed is looked for again when the
  repo's refs change, for a week; then a second tombstone, `landed`, takes the alert back.

### Fingerprint
`state_hash = SHA-256(canonical JSON of the snapshot minus observed_at/last_activity)`.
If the hash equals `last_sent_hash`, **nothing is queued**; the heartbeat covers
liveness. Most sweeps end here, at zero network cost.

### `dirty_since` (computed on the agent, so it survives server outages)
- Clean → dirty: `dirty_since = min(now, oldest mtime among dirty paths)`. The mtime
  part means work that existed *before the tracker was installed* still gets an honest
  age.
- Dirty → dirty: kept as is.
- Dirty → clean: cleared.
- At `paths`+ levels the agent also keeps a per-file `first_seen_dirty` locally, for a
  "this file has been modified for 3 weeks" view.

### Agent DB (SQLite, `~/.local/state/repo-tracker/agent.db`, or the OS equivalent)
```
checkouts(key PK, path, volume_uuid, kind, parent_key, last_hash, last_snapshot, dirty_since, status)
file_ages(checkout_key, path, first_seen_dirty)          -- local only, never sent
worktree_work(checkout_key PK, files, lost, parent_key, lost_at)  -- local only; one row per dirty or lately lost worktree
outbox(seq PK autoincrement, checkout_key UNIQUE, payload, created_at)
meta(device_id, device_token, server_url, hmac_key, last_ack_seq)
```
`outbox.checkout_key UNIQUE` means a new snapshot for a checkout **replaces** its unsent
one, using upsert with a new `seq`. An agent creating 40 worktree states while you're
offline leaves at most one pending row per checkout.

---

## 5. Sync protocol (agent → server, HTTPS, bearer device token, gzip)

### Ingest
```
POST /v1/ingest
{ "device_id": "...", "sent_at": 1765701240,
  "items": [ { "seq": 812, "type": "checkout", "snapshot": {...}, "state_hash": "..." },
             { "seq": 813, "type": "repo_refs", ... },
             { "seq": 814, "type": "tombstone", "checkout_key": "c_…", "reason": "deleted|missing|volume_offline" } ] }
→ 200 { "ack_seq": 814 }
```
- Batches of up to 200 items or 256 KB. On ack the agent deletes `outbox.seq ≤ ack_seq`.
- **Idempotent:** the server applies an item only if `seq > checkouts.last_seq`.
  Replays and retries are harmless.
- Retries use exponential backoff with jitter. Offline for a week? The outbox holds at
  most one row per checkout, so it stays small.

### Reconcile (anti-entropy, so state always converges)
Every 15 min and at startup:
```
POST /v1/reconcile  { "checkouts": [ { "key": "c_…", "state_hash": "…" }, … ] }
→ 200 { "want": ["c_…"], "unknown_to_device": ["c_…"] }
```
- `want`: the server's hash differs or it has never seen that key, so the agent re-queues
  a full snapshot. This fixes any drift: a lost DB, a server restore, bugs.
  It also lists main checkouts whose commit graph the server never received
  (say, sent to a server too old to keep it), at most once every 6 hours each
  and only of agents that send graphs; the agent re-collects them and sends
  their refs again.
- `unknown_to_device`: the server has checkouts for this device that the agent no longer
  reports. They become tombstoned, keeping their last known state, and if that state was
  dirty it becomes an alert.

### Heartbeat and clock skew
- `POST /v1/heartbeat` every 60 s carries agent version, roots mounted and queue depth,
  and sets `device.last_seen`.
- The server computes `skew = server_now − sent_at` and corrects every `observed_at`,
  `dirty_since` and similar timestamp by that amount, so a laptop with a wrong clock
  doesn't produce nonsense ages.

### Versioning
Every item carries `schema`. The server accepts current and current-1, and tells an old
agent to upgrade in the heartbeat response.

---

## 6. Server side

### Tables (Postgres)
```
devices(id, name, os, token_hash, last_seen, skew_s, agent_version, revoked_at)
repos(id, display_name)
repo_identities(repo_id, kind[root_commit|remote_url|forge_repo], value UNIQUE)
checkouts(id, device_id, key, repo_id, kind, parent_id, display_path,
          state jsonb, state_hash, last_seq, observed_at,
          dirty_since, is_dirty, has_unpushed, has_local_only, status[live|stale|missing|offline|deleted])
checkout_events(checkout_id, at, from_hash, to_hash, change jsonb)   -- e.g. {"unstaged": [0, 4]}
compare_cache(repo_id, base_oid, head_oid, ahead, behind)            -- forge compare results
attention_items(id, rule, subject_id, severity, first_seen, last_seen, resolved_at, notified_at)
```

### Ingest transaction
1. Check the device token and that it isn't revoked.
2. For each item, upsert `checkouts` where `seq > last_seq`. Resolve `repo_id` through
   `repo_identities`: any matching root commit or remote merges into an existing repo,
   otherwise a new repo is created. Copies whose names and remotes differ are joined by
   history: each snapshot carries `repo_hints.history` (sampled fingerprints of recent
   first-parent commits plus a Bloom filter of the last 10,000; see `proto.History`), and
   two checkouts are one project when one's newest commits are in the other's history,
   however far behind it is. Projects that merely started from the same template have
   commits of their own past it, so they stay apart.
3. If `state_hash` changed, insert a `checkout_events` row holding only the changed
   fields. That is the history timeline.
4. Update the derived columns (`is_dirty`, `has_unpushed`, …) so the UI's queries are
   plain indexed `WHERE`s.
5. `NOTIFY checkout_changed`. That feeds the live UI over SSE and queues the rules
   engine.

### Derived work (background jobs)
- **Compare:** for each local branch whose OID differs from the forge head, use the
  cached result or call the forge compare API, giving the true ahead/behind/diverged.
- **Rules engine:** runs on change notifications and every 5 min, for time-based rules
  like "dirty > 3 days" or "agent worktree idle > 24 h". Items open, update and resolve
  themselves. Notifications fire on open and on a digest schedule, never repeatedly for
  the same item.
- **Staleness:** a device not seen for longer than X has its checkouts marked `stale`.
  The UI shows "last known state, 4 days ago" instead of pretending it's current.
- **Retention:** `checkout_events` older than 90 days is pruned. Current state is kept
  forever until it's deleted.

---

## 7. Build order (what gets built, in sequence)

| # | Milestone | Done when |
|---|---|---|
| 1 | **Fixture harness.** A script that builds throwaway repos in every tricky state: clean, staged, unstaged, untracked, conflict, mid-rebase, detached, unborn branch, stash, linked worktree, locked/prunable worktree, submodule, renamed file, filename with spaces/newlines/unicode, huge untracked dir | `go test` creates them all in a temp dir |
| 2 | **Collector + porcelain-v2 `-z` parser** | Golden tests pass against every fixture |
| 3 | **`stray status`** (local only): discovery, worktree enumeration, table output | Useful on its own; run it on your machines for a week |
| 4 | **Privacy filter + snapshot + hash + `stray preview`** | Snapshot tests for each level; the deny list is proven by tests |
| 5 | **Agent DB, `dirty_since`, outbox** | Coalescing and restart-survival tests |
| 6 | **Server: enroll, ingest, reconcile, heartbeat** + docker-compose | Agent ↔ server round trip in CI |
| 7 | **Convergence/chaos test.** Kill the server, mutate repos, drop/duplicate/reorder requests, wipe the agent DB, restart | Server state equals ground truth every time |
| 8 | **Event watchers**: `.git` metadata first, then ignore-aware working-tree watches, budget/LRU tiering, overflow → rescan. Backends: inotify, then FSEvents and ReadDirectoryChangesW | Seconds of latency for both metadata and edits; idle CPU 0% (checked with `pidstat` over an hour); one status per save storm |
| 9 | **Derived columns, rules engine, SSE UI** | Attention inbox shows real items |
| 10 | **Forge compare job** | True ahead/behind with no `git fetch` on devices |

Milestones 1–3 need no server, so they're the safe first step.
