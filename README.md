<img src="internal/server/static/icon.svg" alt="" width="96">

# Stray

**Find the work you forgot to push, on every machine you own.**

You fixed something on the laptop last week. Did you commit it? Did you push
it? Which laptop?

GitHub only knows about work you pushed. Stray knows about the rest: it watches
the git repos on all your computers and shows, on one page you host yourself,
what hasn't made it off each machine.

<picture>
  <source media="(prefers-color-scheme: light)" srcset="docs/images/repos.png">
  <img src="docs/images/repos-dark.png" alt="The Repos page: each repo lists the computers holding uncommitted or unpushed work, and its open pull requests">
</picture>

It finds:

- **Uncommitted work**: modified, staged, untracked and stashed changes, which
  computer they're on, and how long they've been there.
- **Unpushed work**: commits and whole branches that exist on only one machine.
- **What coding agents leave behind**: worktrees and branches from Claude, Codex
  and others that were never pushed or cleaned up.
- **Open pull requests and issues**, from GitHub, GitLab and Gitea/Forgejo
  together. Repos on any other git server over HTTPS work too.

The **Attention** page lists what has been sitting too long, and can notify your
phone through [ntfy](https://ntfy.sh):

<picture>
  <source media="(prefers-color-scheme: light)" srcset="docs/images/attention.png">
  <img src="docs/images/attention-dark.png" alt="The Attention page: two repos with work left uncommitted for days">
</picture>

Each repo has a page with every copy of it, and one commit graph that includes
the commits you haven't pushed:

<picture>
  <source media="(prefers-color-scheme: light)" srcset="docs/images/repo.png">
  <img src="docs/images/repo-dark.png" alt="A repo's page: its copies on three computers, and a commit graph with unpushed branches and uncommitted work">
</picture>

Stray only reports. It never commits, pushes or edits your code, and file
contents never leave your machines. Names of branches and changed files and
commit subjects do go to your server; [you can limit that](#how-it-works).

<sub>Screenshots show made-up demo data.</sub>

## How it works

A small agent on each computer reports to a server you run, such as on a NAS.

- **Agent (`stray`)** on each machine: an event-driven watcher (inotify /
  FSEvents-via-kqueue / ReadDirectoryChangesW through fsnotify) that runs
  `git status` only for the checkout that changed. Idle CPU is zero.
- **Server (`strayd`)**: one small container with SQLite, built for a NAS
  (~20 MB RAM idle). Server-rendered UI with live updates, forge sync, open pull
  requests and issues from every forge, an
  attention inbox, ntfy push notifications, webhooks, and CI subscriptions.
- **Privacy first**: by default only metadata leaves a machine (branch names,
  ahead/behind, names of changed files, commit subjects), never file contents.
  Line stats are opt-in per root or repo, and `stray settings` switches a
  folder to counts instead of names; secrets-looking paths are never sent; paths can be
  HMAC-hashed.
  Run `stray preview` to see exactly what would be sent.

Stray used to be called repo-tracker, and its command `rt`. To move a machine from
then, run `stray update` once it has v0.5.4 or later: that renames the program,
service, git hooks and saved data, and nothing needs to be set up again. Until
it's done, everything keeps working under the old names, and so do environment
variables from then (`RT_…`, now `STRAY_…`) and a repo's `.repo-tracker.yml` (now
`.stray.yml`).

Docs: [PLAN.md](PLAN.md) · [sync design](docs/sync-design.md) ·
[Synology setup](docs/synology.md) · [CI subscriptions](docs/ci.md) ·
[Read-only debug access](docs/debug-access.md) ·
[User accounts](docs/multi-user.md)

## Quick start

**Server** (Docker / Synology Container Manager, see [docs/synology.md](docs/synology.md)):

```sh
STRAY_ADMIN_USER=you STRAY_ADMIN_PASSWORD=change-me docker compose -f deploy/docker-compose.yml up -d --build
```

For auto-deploy, CI publishes an image on every push and the NAS pulls
`:stable` on a schedule (`deploy/compose.nas.yml` + `deploy/nas-update.sh`).

Open `http://<host>:8080`, log in as `you`, add forge tokens under **Forges**, and
create an enrollment code under **Devices**.

**Each machine:**

```sh
curl -fsSL https://raw.githubusercontent.com/Jacob-Rose/stray/main/install.sh | sh
# Windows (PowerShell): irm https://raw.githubusercontent.com/Jacob-Rose/stray/main/install.ps1 | iex
stray enroll http://<host>:8080 XXXX-XXXX
cd ~/code && stray add     # track this folder (asks first); repeat for every folder with repos, removable drives too
stray status               # what's dirty / unpushed right now, locally
stray service install      # watcher at login (systemd --user / launchd / Task Scheduler)
stray ui                   # this machine's repos in the browser (localhost only)
stray hooks install        # optional: tag commits made by coding agents (git ≥ 2.54)
```

## Agent commands

```
stray add [path] [--privacy meta|paths|stats] [-y]   track this folder (or path); asks first
stray roots add <path> ...     the same      stray roots list | remove <path>
stray ignore <path>            never report this repo/folder
stray privacy <path> <level>   per-repo override
stray settings                 change these in one screen: names or counts per folder, updates, …
stray config [key [value]]     hide_paths, deny_extra, path_hash_key, auto_update
stray status [--all]           every tracked checkout (scans now)
stray ui [--port N]            the same in your browser: every remote's push status, changed files
stray preview [<name>]         exactly what would be sent
stray sync                     scan once, upload, exit
stray daemon [--log file]      watcher + sync loop in the foreground
stray service install|uninstall|status
stray hooks install|uninstall|status
stray mark <tool> | --clear    tag the current worktree as agent work
stray update [--check]         install the latest release
stray uninstall [--purge | --keep-data] [-y] [--dry-run]
```

**Updates:** the daemon checks GitHub Releases daily (releases are only
ever cut from the `stable` branch, see [Releasing](#releasing)) and installs a newer
version itself (checksum-verified, then restarts in place). `stray update`
does it now, `stray update --check` only looks, and `stray config auto_update off`
turns the automatic part off. Builds from `go install` are development
builds and never update themselves. On Windows, see
[Updating the agent on Windows](#updating-the-agent-on-windows) first.

**Uninstalling:** `stray uninstall` stops and removes the background service, the
global git hooks, temporary files, logs and the program itself, on Linux, macOS and
Windows. It then asks, separately, whether to delete the saved data: tracked
folders, settings, the enrollment, and agent tags in your repos' git folders.
The default is to keep it, so a later install carries on where it left off
(`--purge` deletes and `--keep-data` keeps without asking; `-y` alone keeps).
`--dry-run` only shows what would go. The PATH entry the installer added goes
too, unless other programs are in that folder. Your repositories are never
touched. It leaves the `.stray-volume` file on removable drives, which
your other machines use to recognise them, and the machine's entry on the
server, which you can revoke under **Devices**.

**Administrator rights:** none are needed, on any system: run the installer and
`stray` as yourself, without sudo or an Administrator window. The exceptions are
things an administrator made, like a Windows background task created in an
Administrator window (older versions needed one) or a program in Program Files.
Windows then asks for the rights for that one step; over SSH or in a script,
where nobody can answer, the command stops and says what to do.

**Several workspaces, deleted folders:** every clone and worktree is
tracked on its own, even many of the same repo on one machine. Deleting one
(or `git worktree remove`) reports just that one as deleted. A tracked folder
that no longer exists shows as `[missing]` in `stray roots list` (unless it may
be an unplugged drive), its repos are reported deleted, and the next `stray add`
drops it. Moved a folder? `stray add` it in the new place.

**macOS folder access:** macOS blocks background jobs from Documents,
Desktop, Downloads and iCloud Drive until you approve them, so `stray sync`
in Terminal can work while the service sees nothing. The daemon logs
`can't read tracked folder` (in `~/Library/Logs/stray.log`) and
`stray status` prints `no access:`. Approve the prompt, or add the `stray`
program under System Settings → Privacy & Security → Full Disk Access, then
`launchctl kickstart -k gui/$(id -u)/dev.stray.agent`. Until then,
those repos keep their last state on the server; they're not reported
deleted.

**Submodules:** an initialized submodule whose remote is yours is tracked
like any other checkout (unpushed commits, dirty files and all). "Yours"
means under a namespace the server knows from your forges: your login on
each forge (by any of its host names) and the other owners you opted in to.
Before the server has told the agent (or with no forge connected), a
submodule counts as yours when it shares its superproject's host and owner.
Third-party submodules stay a single dirty entry in their parent.

A repo can carry its own `.stray.yml` (`privacy:`, `ignore:`, `name:`);
it can only lower privacy.

## Layout

| Path | What |
|---|---|
| `cmd/stray` | Agent + CLI, the `stray` command (Go, no cgo; Linux, macOS, Windows) |
| `cmd/strayd` | Server |
| `internal/proto` | Wire protocol (snapshot schema v1): the contract between `stray` and `strayd` |
| `internal/gitx` | git plumbing: porcelain v2 status, refs, worktrees, remotes |
| `internal/agent` | Discovery, collection, privacy filter, outbox, daemon, agent detection |
| `internal/forge` | GitHub and Gitea/Forgejo API clients |
| `internal/server` | HTTP API, SQLite migrations, rules, UI templates |
| `deploy/` | Dockerfile + docker-compose |
| `action.yml` | CI reporting action (GitHub + Gitea Actions) |

## Releasing

Work lands on `main`. `stable` is what everything installed runs:

| | `main` | `stable` |
|---|---|---|
| Server image | `:main` (try it) | `:stable` (the NAS), plus `:<version>` + `:latest` per tag |
| Agent (`stray`) | nothing | a `v*` tag publishes the GitHub release that `stray update`, the daemon and the installers fetch |

```sh
make release V=v1.2.3   # fast-forward stable to main, tag it, push both atomically
```

CI refuses any `v*` tag whose commit isn't on `stable` (no release, no
image), so a stray tag can't reach machines.

## Develop

```sh
make            # fmt, vet, test, build → bin/stray, bin/strayd
make cross      # every shipped OS/arch builds without cgo
make run-server # strayd on :8080 with ./data, password "dev"
```

### Updating the agent on Windows

Until releases are signed, Windows Defender blocks the downloaded program, so
don't use `stray update` or `install.ps1` on a Windows development machine. Build
it there and swap it in, from the repo folder in PowerShell:

```powershell
$env:CGO_ENABLED = '0'
$stray = "$env:LOCALAPPDATA\Programs\stray\stray.exe"
& "C:\Program Files\Go\bin\go.exe" build -trimpath -ldflags "-s -w -X github.com/Jacob-Rose/stray/internal/version.Commit=$(git rev-parse --short HEAD)" -o bin\stray.exe ./cmd/stray
if ($LASTEXITCODE) { throw 'build failed' }

# A running program can't be overwritten.
Get-Process stray, rt -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep 1
New-Item -ItemType Directory -Force (Split-Path $stray) | Out-Null
$exe = $stray
"rt.exe", "stray.exe" | ForEach-Object { "$env:LOCALAPPDATA\Programs\rt\$_" } |   # where it used to be
  Where-Object { Test-Path $_ } | ForEach-Object { $exe = $_ }
Copy-Item bin\stray.exe $exe -Force
& $exe service install                                # also moves old names over
& $stray version
```

This leaves the version as `dev` on purpose: a build stamped with a release
version would auto-update to the next, blocked, release. Repeat it after
pulling agent changes.

**Agent threads and worktrees** (T3 Code, Claude Code): a thread starts in
the main checkout to read and answer, and moves to its own worktree and branch
only once it changes something. `.claude/settings.json` enforces that: file
edits in a checkout on `main` or `stable` are refused with a pointer to
`t3_worktree_handoff` (`STRAY_ALLOW_MAIN_EDITS=1` lets them through). Run
`make hooks` once per clone to be told which worktrees are left over: those
whose branch has landed on main (squash merges too), and agent branches
(`t3/*`, `claude/*`, `codex/*`) nobody committed on and nobody has touched for
a day (a deleted chat). Worktrees with uncommitted changes, locked ones, and
ones a running process is inside of never count. Nothing is removed unless you
run `make prune-worktrees` (`N=1` only lists), or let the hooks do it in this
clone with `git config stray.pruneWorktrees true`. Removing a worktree
also deletes its local branch and its git-ignored files (a local `.env`, build
output).

## License

Copyright (C) 2026 Jake Rose. Licensed under the
[GNU General Public License v3.0](LICENSE) (`GPL-3.0-only`): use it, change it
and share it, but if you distribute a modified version, its source has to be
available under the same license.

Please send improvements here as issues or pull requests rather than
maintaining a separate public fork. That's a request, not a license condition.
