# Running the server on a Synology NAS

The server (`strayd`) is a single static Go binary in a distroless image with
SQLite in a `data/` folder next to the compose file. Idle, it uses ~15–25 MB of RAM and no CPU; the compose
file caps its memory at 128 MB (no CPU cap: DSM kernels can't enforce one). DSM 7.2+ with **Container Manager**
is assumed (x86_64 or ARM64 models).

## 1. Publish the image from CI (once)

Push this repo to GitHub or your Gitea/Forgejo. `.github/workflows/image.yml`
then builds the image for amd64 and arm64 on every push to `main` or
`stable` (after the tests pass) and pushes it to a registry:

| Host | Image | Setup |
|---|---|---|
| GitHub | `ghcr.io/jacob-rose/stray:stable` | none |
| Gitea/Forgejo | `<gitea-host>/<you>/stray:stable` | repo variable `REGISTRY=<gitea-host>`, secret `REGISTRY_TOKEN` (token with `write:package`), and an Actions runner with Docker |

Tags: `:stable` follows the stable branch (run this one), `:main` follows
main (for trying changes before promoting them), `:sha-<commit>` pins one
build, and a `v1.2.3` tag on stable also publishes `:1.2.3` and `:latest`.
See [Releasing](../README.md#releasing).

If the package is private, log the NAS in once (SSH as an admin, `sudo -i`):

```sh
docker login ghcr.io -u Jacob-Rose         # password: a token with read:packages
# or: docker login <gitea-host> -u <you>
```

## 2. Set up the NAS (once)

Create `/volume1/docker/stray` and put two files from `deploy/` in it,
`compose.nas.yml` and `nas-update.sh`, plus a `.env`:

```
STRAY_IMAGE=ghcr.io/jacob-rose/stray:stable
STRAY_ADMIN_USER=<your username>
STRAY_ADMIN_PASSWORD=<a long password>
```

Container Manager → **Project** → **Create**, path
`/volume1/docker/stray`, source "Use existing docker-compose.yml",
and pick `compose.nas.yml`. (Or over SSH: `docker compose -f compose.nas.yml up -d`.)

**Update by hand:** Container Manager → Project → stray →
**Action → Build** (or Stop, then Start). Thanks to `pull_policy: always` in
the compose file, that pulls the newest image and recreates the container.
No SSH needed.

**Auto-update:** Control Panel → **Task Scheduler** → Create → Scheduled
Task → *User-defined script*. User `root`, every 15 minutes, command:

```sh
sh /volume1/docker/stray/nas-update.sh
```

It finds the running Stray container and updates the project it belongs
to, whatever Container Manager named it and whatever the compose file is called
(Container Manager may require `docker-compose.yml`; renaming is fine).
It pulls the image and recreates the container only when the image changed,
then prunes the old one. Updates are logged to `update.log` next to the script.
When nothing changed, the only cost is one small registry request. From
a push to `stable` to running on the NAS takes the CI build time plus up to
one interval.

The image used to be called `repo-tracker`, which gets no more updates. To move
over, replace `nas-update.sh` with today's (an older one doesn't recognize the
new name), set `STRAY_IMAGE` as above and run **Action → Build**.

To pin a version instead of following `stable`, set `STRAY_IMAGE=…:1.2.3` (or
`:latest` for tagged releases only). `:main` runs unreleased work.

### Without a registry (build on the NAS)

Copy the whole repository to the NAS and create the project from
`deploy/docker-compose.yml`, which builds from source (a few minutes, ~1 GB
RAM while compiling). Updating means copying the new source and running
**Action → Build** again.

## 3. Reach it

The UI and agent API are on port 8080. Agents only make outbound requests to
the server, so the NAS never connects to your machines.

- **Tailscale** (recommended): install the Tailscale package on the NAS and on
  your machines; use `http://<nas-name>:8080` from anywhere.

  To have the Devices page put the NAS's tailnet name in the `stray enroll`
  command (instead of whatever address your browser used), uncomment the
  `tailscaled.sock` line under `volumes:` in the compose file. Check the path
  over SSH first: `ls -l /var/packages/Tailscale/var/tailscaled.sock`. Two
  caveats: the socket gives the container full control of the NAS's
  Tailscale (strayd only reads status, but `:ro` doesn't restrict a socket),
  and after the Tailscale package updates or restarts, restart the project
  so the mount picks up the new socket. Without it, or with Tailscale down,
  the page falls back to your browser's address. A **Public URL** set under
  Settings takes precedence over both.
- **LAN + HTTPS:** Control Panel → Login Portal → Advanced → **Reverse Proxy**:
  source `https://repos.<your-domain>:443` → destination `http://localhost:8080`.
  No custom headers or WebSocket settings are needed (the UI uses Server-Sent
  Events). Raise the proxy read timeout to at least 90 s so agent long-polls
  aren't cut off.

Tokens and the session cookie travel in every request, so use HTTPS or
Tailscale for anything beyond your own LAN.

## 4. First login, enroll machines

1. Open the UI, log in as `STRAY_ADMIN_USER` (`admin` if you left it out) with `STRAY_ADMIN_PASSWORD` (if you left it empty, the
   generated password is in the container log and in `data/admin-password`).
   Change either on the **Account** page. The variables are only read on the first
   start; if you get locked out later, see
   [multi-user.md](multi-user.md#first-start-and-being-locked-out).
   To add people: **Users**.
2. **Forges** → add GitHub and/or Gitea tokens (read-only scopes;
   a fine-grained GitHub token needs *Metadata*, *Contents*, *Pull requests* and *Issues*,
   and can't read other people's repos you collaborate on: those need a classic one with `repo`;
   a Gitea one *repository*, *issue*, *user* and *organization*).
3. **Devices** → *New enrollment code*, then on each machine:

```sh
stray enroll https://repos.example.lan XXXX-XXXX
stray roots add ~/code
stray service install      # runs the watcher at login
```

## Data and backups

Everything lives in `data/` next to the compose file
(`/volume1/docker/stray/data`, mounted at `/data` in the container):
`stray.db` (+ `-wal`/`-shm`), `secret.key` (encrypts forge tokens),
`admin-password` if generated, and `backups/`. So backing up the
`stray` folder (Hyper Backup, snapshots) backs up the data.

The live database can be mid-write when a backup runs, so the server also
writes a consistent copy once a day to `data/backups/stray-YYYY-MM-DD.db` and
keeps the last 7. To restore, stop the project, replace
`data/stray.db` with a backup (delete the `-wal`/`-shm` files), and
start it again. **Keep `secret.key` with the database**: without it, stored
forge tokens can't be decrypted (you'd just re-enter them).

The container runs as root (`user: "0:0"`) so it can write to the shared
folder without changing ownership over SSH.

## Optional settings via environment

Any server setting can be pinned with an `STRAY_<SETTING>` variable, which
overrides the value from the UI at every start:

| Variable | Purpose |
|---|---|
| `STRAY_NTFY_URL` | The first admin's ntfy topic for push notifications |
| `STRAY_NOTIFY_MIN` | What the first admin is notified for: `alert` (default), `warn` or `info` |
| `STRAY_PUBLIC_URL` | Server URL used in notification links |
| `STRAY_WEBHOOK_SECRET` | Secret for `/hooks/github` and `/hooks/gitea` |
| `STRAY_CI_TOKEN` | Token for `POST /v1/ci` (see [ci.md](ci.md)) |
| `STRAY_REQUIRE_TWO_FACTOR` | `1`: everyone must use [two-factor sign-in](multi-user.md#two-factor-sign-in) |
| `STRAY_FORGE_POLL_MINUTES` | Forge poll interval (default 15) |

Not a setting but also read from the environment: `STRAY_TRUSTED_PROXIES`, the
addresses or ranges (`172.18.0.0/16`, comma separated) of reverse proxies that
tell the server who a visitor is. A proxy on the NAS itself (DSM's, or Tailscale
Serve and Funnel) needs no entry; one in another container does. Without it,
everyone behind that proxy shares one limit on wrong passwords, and the log of
sign-ins shows the proxy's address. Devices on your own network can pretend to
be another address if Docker hides theirs, which only gets them more guesses.

## Updating

Automatic with the scheduled task above. To update right away: Container
Manager → Project → **Action → Build**, or Task Scheduler → **Run**.
Check what's running at `http://<nas>:8080/version` (the commit).
The schema is created on first start.
To roll back, set `STRAY_IMAGE` to an older `:sha-<commit>` tag and run the script.
Before v0.5.4 the database was called `rtd.db`: to go back that far, stop the
project, rename `data/stray.db` (and `-wal` if it's there) to `data/rtd.db`, then
start the older version. Otherwise it starts with an empty database.
