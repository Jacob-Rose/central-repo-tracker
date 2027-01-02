# Stray — game plan

Goal: one place that knows about every repo you own, across every forge (GitHub,
self-hosted Gitea/Forgejo, more later), and across every machine you work on, including
work that isn't pushed: uncommitted, staged, untracked, stashed, unpushed branches.
That way nothing gets lost on a laptop you haven't opened in three weeks.

---

## 1. Architecture

Three parts, each with one job:

```
 ┌───────────────┐   outbound HTTPS only   ┌──────────────────────────┐   API + webhooks   ┌──────────┐
 │ Agent (every  │ ──── snapshots ───────▶ │ Server (Docker, self-    │ ◀────────────────▶ │ GitHub   │
 │ machine)      │ ◀─── "refresh" hint ─── │ hosted next to Gitea)    │ ◀────────────────▶ │ Gitea    │
 │ git status,   │                         │ Postgres, forge sync,    │                    │ (others) │
 │ fs watcher    │                         │ compare engine, web UI   │                    └──────────┘
 └───────────────┘                         └──────────────────────────┘
                                                      ▲
                                                      │ browser / tray app
                                                      ▼
                                                    You
```

**Is a central server really needed?** For this, yes. Machine A has to see what machine B
reported while B is asleep, so the state has to live somewhere that is always on. You
already self-host Gitea, so the obvious place is a `docker compose` stack on the same box.
A peer-to-peer design (Syncthing-style) is possible but much more complicated, and it
still can't show you a machine that is offline. Skip it.

**Reachability:** the agents only make outbound requests, so the server never has to
reach into your laptops. Put the server on Tailscale (or behind a Cloudflare Tunnel) so
laptops can reach it when you're away from home. That also decides whether GitHub
webhooks can reach it (see §4).

### Suggested stack
| Part | Choice | Why |
|---|---|---|
| Agent | **Go**, one static binary | Cross-compiles to Linux, macOS and Windows; `fsnotify`; `kardianos/service` for systemd/launchd/Windows services; tiny footprint |
| Git access | **Shell out to the `git` CLI**, not go-git/libgit2 | Status output that is exactly right, respects your config (`safe.directory`, fsmonitor, untracked cache), handles worktrees, LFS and sparse checkouts. `git status --porcelain=v2 --branch --show-stash` gives almost everything in one call |
| Server | Go (shares protocol types with the agent) | Alternatively TypeScript/Bun if you'd rather; the protocol is the contract |
| DB | SQLite (WAL) on server and agent | One container on a NAS; ~20–40 MB RAM |
| Protocol | JSON over HTTPS, versioned schema (or Connect-RPC/protobuf) | |
| UI | Server-rendered HTML templates + vanilla JS, embedded in `strayd`, live updates over SSE | No build step; cheap on a NAS |
| Packaging | goreleaser → AUR, Homebrew, .deb/.rpm, scoop/winget | "Installable on every computer" |

---

## 2. Data model (core concepts)

- **Forge account**: a GitHub or Gitea login. The server holds the tokens, encrypted at
  rest. **Agents never hold forge credentials.**
- **Repo (canonical)**: a repository identity. Matched by normalized remote URL
  (`git@github.com:x/y.git` ≡ `https://github.com/x/y`). The fallback is the **root
  commit SHA**, which also catches local-only repos, mirrors, and the same project on
  GitHub and Gitea at once.
- **Device**: an enrolled machine with a name, OS, last-seen time and a revocable token.
- **Checkout**: one repo on one device at one path. A device can have several checkouts
  of the same repo. Each checkout has a `kind`: `main`, `linked-worktree` or
  `standalone-clone`. A linked worktree points to its parent checkout through
  `parent_checkout_id`, because the two share one object store and set of refs. See §3a.
- **Agent attribution** (optional, on any checkout): `{tool, confidence, source}`. For
  example `{claude-code, high, path-pattern}` or `{unknown-agent, low, branch-prefix}`.
- **Snapshot**: the latest state of a checkout, plus a short history of changes so you
  can see "dirty since…".

### What a snapshot holds
- Current branch / detached HEAD, HEAD SHA, upstream, ahead/behind
- Every local branch with its SHA and upstream. Flags: **local-only branch** (never
  pushed) and **gone upstream**
- Counts: staged, unstaged, untracked, conflicted. Stash count and age of the oldest stash
- In-progress operation: merge, rebase, cherry-pick, bisect
- **`dirty_since`**: when the working tree first stopped being clean. This is the number
  behind "you forgot to commit this 11 days ago."
- Optional, depending on privacy level: file paths with status codes, and diffstat (+/−
  line counts)
- Submodules, worktrees, LFS presence

### Ahead/behind without fetching on every device
Remote-tracking refs on a laptop are only as fresh as its last `git fetch`. Instead, the
**server already knows the true branch heads from the forge API**, so the comparison runs
on the server:
- If the local SHA equals the forge SHA, it's in sync.
- If it isn't, the server calls the forge's compare API (GitHub
  `/compare/{base}...{head}`, Gitea `/compare`) to get ahead/behind/diverged.
  Results are cached by SHA pair.
- Optional per-repo setting: the agent runs `git fetch` in the background. This is
  **off by default**, because it touches credentials and network.

---

## 3. The agent (the part that needs the most care)

> The full technical design for collection and sync is in
> [docs/sync-design.md](docs/sync-design.md).

### Discovery
- You configure **roots** (e.g. `~/code`, `/run/media/<you>/<drive>/repos`). The agent
  walks them looking for `.git` dirs and files, skips `node_modules` and similar, and
  respects depth limits.
- **Removable drives matter here**: your repos live on `BRIDGE`. When a root disappears,
  mark its checkouts **"volume offline"**, not deleted. Better still, write a volume
  marker file (`.repo-tracker-volume` holding a UUID) at the drive root. Then if the same
  drive is plugged into a *different* computer, it shows up as the same checkouts on a
  roaming volume instead of duplicates.

### Watching (cheap and accurate)
Watching every file in every working tree with inotify blows past watch limits and burns
battery. Use a hybrid instead:
1. **fsnotify only on `.git` metadata**: `HEAD`, `index`, `refs/`, `packed-refs`,
   `logs/HEAD`, `MERGE_HEAD`/`rebase-*`. These catch commits, checkouts, staging and
   pushes almost instantly.
2. **Debounced `git status`** (e.g. 2 s after the last event) to rebuild the snapshot.
3. **Ignore-aware working-tree watches** for edits that don't touch `.git`. Only
   directories git doesn't ignore are watched, so `node_modules`, `target` and the like
   are skipped. Uses inotify, FSEvents or ReadDirectoryChangesW. There's **no constant
   polling**: only a rescan on startup, mount, resume or lost events, plus an optional
   12 h backstop. See [docs/sync-design.md §1](docs/sync-design.md).
4. Send only the **diff** of a snapshot when something changed, plus a heartbeat.

### Offline-first
Snapshots go into a local queue (SQLite/bbolt) and flush when the server is reachable.
The UI shows "last reported 3 days ago" honestly instead of pretending things are live.

### Runs as *your user*, not root
It runs as a systemd `--user` unit, a launchd LaunchAgent, or a Windows per-user startup
task. It only sees what you can see.

### CLI
`stray enroll <code>`, `stray status` (local view, no server needed), `stray roots add`,
`stray preview` (prints the exact JSON that would be sent), `rt pause`, `stray ignore <path>`.

---

## 3a. Worktrees and agent work

Coding agents (Claude Code, Codex, Cursor, T3 Code, Conductor and others) create
worktrees, and sometimes throwaway clones, all the time. They put them in odd places
(`.claude/worktrees/`, app data dirs, `/tmp`) and walk away from them. This is now the
most likely place for work to get lost, so it gets first-class treatment.

### Discovery: start from the repo, not the filesystem
- Don't rely on scanning the roots. Every linked worktree is registered in its main
  repo at `<common-git-dir>/worktrees/<name>/gitdir`, and that file holds the worktree's
  real location. The agent reads `git worktree list --porcelain` (or those files
  directly) for every main checkout it knows about. **That finds worktrees wherever an
  agent put them, even outside your configured roots.**
- Worktrees outside the roots are tracked because their parent repo is tracked, and they
  inherit the parent's privacy level. The deny list and `off` still apply.
- The reverse case: if a scan finds a worktree whose `.git` *file* points to a main repo
  the agent doesn't know yet, that main repo is added as well.
- Standalone clones made by agents (not worktrees) are found by the normal root scan.
  They're linked to their sibling checkouts by root-commit SHA and remote URL, so they
  appear under the same canonical repo.

### Watching
- Watch `<common-git-dir>/worktrees/` itself, so worktree add and remove show up
  instantly.
- Each worktree has its own `HEAD`, `index` and `logs/HEAD` under
  `.git/worktrees/<name>/`. Watch those just like a main checkout's (§3). The shared
  `refs/` is watched once per repo, not once per worktree.
- Agents can create and delete dozens of worktrees an hour. Coalesce events per repo and
  rate-limit uploads, so a busy agent session sends one batched update instead of a flood.

### Extra state per worktree
- `locked` (and the reason), `prunable`, and **missing** (registered, but the directory
  is gone, e.g. `/tmp` was wiped or a removable drive was unplugged)
- `created_at`, taken from the creation time of `.git/worktrees/<name>`
- Its branch, and whether that branch is **merged** into the default branch, **pushed**,
  or **local-only**
- Last activity: the newest of reflog, index write and working-tree mtime sample
- `ephemeral: true` when it lives under a temp path

### Attribution: which agent made this?
These are best-effort heuristics, all configurable in a detectors file:
1. **Path patterns**, e.g. `**/.claude/worktrees/**`, plus whatever app-data paths each
   tool uses. The default list has to be checked against each tool, because they change.
2. **Branch name prefixes**, e.g. `claude/`, `codex/`, `cursor/`, `agent/`.
3. **Commit trailers** on the worktree's unpushed commits, e.g.
   `Co-Authored-By: Claude …`.
4. **An optional explicit marker**: a tiny hook (a Claude Code hook, git
   `post-checkout`, or `stray mark`) writes `.git/worktrees/<name>/repo-tracker.json`
   with `{tool, session_id}`. This is the most reliable source and costs nothing when
   it's absent.

Each result records which signal produced it and how confident it is. **Privacy:** only
the tool name and session id are reported. Prompts and task titles are never read. A
per-repo `agent_detail: off|tool|session` setting caps even that.

### Agents in the cloud
Cloud agents (Codex cloud, Claude Code on the web, Copilot coding agent) work in remote
sandboxes that no local agent can see. They show up through the **forge side** instead,
as branches with agent prefixes and as draft PRs. The server tags those branches with the
same detectors, so the "Agent work" view covers local and cloud agents together.

### Attention rules this adds
- **Abandoned agent worktree with uncommitted or unpushed work** (idle > N hours, default
  24). This is the top-priority alert.
- **Missing worktree that had dirty state at its last report.** The work may already be
  gone, and the alert says so honestly.
- **Agent branch never pushed, and its worktree was deleted.** The commits only exist in
  the main repo's refs now.
- **Safe to clean**: clean worktree whose branch is merged or pushed. Offer a
  copy-to-clipboard `git worktree remove` command. The tracker never runs it.
- **Worktree sprawl**: more than X worktrees on one repo/device.

---

## 4. Forges and "subscribing" a project

### Inventory (pull)
A `Forge` adapter interface: `ListRepos`, `ListBranches`, `Compare`, `RegisterWebhook`.
- **GitHub**: start with a fine-grained PAT (simplest), then move to a **GitHub App**.
  A GitHub App installed on "all repositories" sends webhooks for every repo, including
  new ones, with no per-repo setup. Poll with ETags/`If-None-Match` so polling is nearly
  free against rate limits.
- **Gitea/Forgejo**: API token or OAuth2. As the instance admin you can add a
  **system-wide webhook**, so one hook covers every repo. Forgejo's API is compatible, so
  that support comes for free.
- Later: GitLab, Codeberg (Forgejo), Bitbucket, using the same interface.

### Push-based updates
Webhooks give you live updates when you push from anywhere, including the web UI or CI.
If GitHub can't reach the server (home lab behind NAT), either use the Tailscale
Funnel/Cloudflare Tunnel or fall back to polling every few minutes. Both paths feed the
same pipeline.

### The "Actions" idea
You asked about subscribing a single project through Git Actions. That's worth doing,
but as an **opt-in extra**, not the main mechanism:
- Publish a small reusable action, `repo-tracker/report@v1`. Gitea Actions runs
  GitHub-style actions as well, so one action covers both forges. On push or on a
  schedule it POSTs repo metadata plus **CI status** to the server using a per-repo
  ingest token.
- A committed `.repo-tracker.yml` in a repo can set per-project preferences: display
  name, tags, "alert me if dirty longer than X days," and the privacy level. The agent
  reads it locally and the server reads it through the API.
- Why it isn't the primary mechanism: the GitHub App and the Gitea system webhook already
  cover *all* repos with no per-repo work. The action is the right tool for repos on
  forges you don't administer, and for attaching CI results.

---

## 5. Privacy and security (first-class, not an afterthought)

**Principle: metadata by default, contents never.** The server can't run anything on
your machines.

| Level | What leaves the machine | Default for |
|---|---|---|
| `off` | nothing; repo is invisible | anything matching ignore globs |
| `meta` | branch names, SHAs, counts, timestamps | opt-in per root/repo |
| `paths` | + file paths with status codes, commit subjects | **default** |
| `stats` | + per-file diffstat (+/− lines) | opt-in |
| `content` | diffs, end-to-end encrypted | maybe much later, probably never |

- Configure it per root and per repo, and override it from `.repo-tracker.yml`. A
  committed file can **lower** the level but never raise it.
- Path hygiene: send repo paths relative to the root, with the home directory
  replaced by `~`. Optionally hash paths so only an alias is stored.
- Built-in deny list (never even send the *path*): `.env*`, `*.pem`, `*.key`,
  `id_*`, `secrets.*`, and so on, and you can add your own.
- **`stray preview`** shows exactly what gets sent. There's also a local audit log of every
  upload.
- **The agent only connects outbound.** The server can at most ask the agent to "please
  re-scan now." It never runs commands remotely and never writes to repos.
- Device enrollment uses a short-lived code from the UI, which gives each device its own
  token. Tokens can be revoked per device. TLS everywhere.
- Forge tokens live only on the server, are encrypted at rest, and use the narrowest
  scopes possible (read-only metadata/contents, webhooks).
- Server data is yours, on your hardware. Snapshot history is pruned on a schedule
  (e.g. keep 90 days).

---

## 6. UI

- **Matrix view**: rows are repos, columns are devices, each cell shows that checkout's
  state (✓ clean & synced, ↑ unpushed, ↓ behind, ● dirty, ⚠ conflict/rebase, ⌀ not
  cloned there).
- **Attention inbox**, the view that actually solves the problem:
  "dirty for more than N days," "commits never pushed," "local-only branches," "old
  stashes," "device X hasn't reported in 2 weeks and had dirty repos."
- Repo detail: forge info (all forges it lives on), branches by device, CI status,
  history. Each device's checkout expands into a **tree of its worktrees**, with the
  agent badge, state and age on each.
- **Agent work view**: every agent worktree and agent branch across all machines and
  forges, grouped as active / idle / abandoned-with-work / safe-to-clean.
- Device detail: every checkout on that machine, plus volume state.
- Notifications: a daily digest plus optional immediate alerts through
  ntfy/Gotify/email/desktop (from the tray app).

---

## 7. Phases

Each phase can be shipped and used on its own.

**Phase 0: Skeleton** (small) ✅ done 2026-12-14
Monorepo (`/agent`, `/server`, `/web`, `/proto`), versioned snapshot schema,
`docker-compose.yml` (server + Postgres), CI, goreleaser config.

**Phase 1: Forge inventory** ✅ done
GitHub and Gitea adapters, account linking, polled sync of repos and branches, and a list
UI showing every repo across forges, de-duplicated. *This is already useful.*

**Phase 2: Agent v1, branch tracking** ✅ done
Discovery, enrollment, `stray status`, periodic reporting of branches, HEAD, upstream and
local-only branches. Server-side compare against forge heads. Matrix view.
**Worktree discovery goes in from day one** (`kind`, `parent_checkout_id`, discovery
via `git worktree list`). It's cheap now and painful to retrofit into the data model.

**Phase 3: Working-tree state** ✅ done
Staged/unstaged/untracked/conflicts, stash, in-progress operations, `dirty_since`,
privacy levels, deny list, `stray preview`, Attention inbox. Includes per-worktree state:
locked, prunable, missing, merged/pushed.

**Phase 4: Real time** ✅ done (digest e-mails not built; ntfy only)
fsnotify on `.git` plus debounced status, including `.git/worktrees/` and each
worktree's own metadata. Event coalescing for agent churn. Webhooks (GitHub App, Gitea
system hook), SSE live UI, notifications and digest.

**Phase 4.5: Agent awareness** ✅ done (config-based global hooks instead of sample hooks; PR tagging not built)
Detectors file (path, branch prefix, commit trailer, marker), `stray mark` and sample
hooks, forge-side tagging of agent branches and PRs, Agent work view, the abandoned /
missing / safe-to-clean / sprawl rules.

**Phase 5: Subscriptions and CI** ✅ done
`repo-tracker/report` action (works on both GitHub and Gitea Actions),
`.repo-tracker.yml`, CI status in the UI.

**Phase 6: Polish** partly done: `stray service` (systemd/launchd/Task Scheduler), Synology guide,
release workflow (multi-arch image + goreleaser). Still open:
Packages for every OS, a Tauri tray app ("3 repos need attention"), roaming-volume
support, "open in editor" deep links, other forges, and maybe encrypted content snapshots.

---

## 8. Open decisions

1. ~~**Language**~~: decided. Go for agent and server. **SQLite on both sides**
   (pure-Go `modernc.org/sqlite`): the server runs as one small container on a
   Synology NAS, so there's no separate Postgres. The UI is **server-rendered
   HTML + a little vanilla JS** (SSE for live updates), with no Node build step.
2. **Where the server lives**: the same box as Gitea? Is Tailscale already in use?
3. ~~**Default privacy level**~~: decided. `paths`: counts alone don't say what was
   left uncommitted.
4. **Forge auth for GitHub**: start with a PAT, or go straight to a GitHub App?
5. **Should the agent ever `git fetch`?** It defaults to no; the server compares against
   the forge instead.
6. **Which agent tools do you actually use?** That decides which path patterns and
   branch prefixes ship as defaults, and which tools get a sample marker hook first.
7. **How long before an agent worktree counts as abandoned?** The default is 24 h idle.
