# Running the server on a Synology NAS

The server (`rtd`) is a single static Go binary in a distroless image with
SQLite on a volume. Idle, it uses ~15–25 MB of RAM and no CPU; the compose
file caps it at 128 MB and half a core. DSM 7.2+ with **Container Manager**
is assumed (x86_64 or ARM64 models).

## 1. Get the files onto the NAS

Copy this repository to a shared folder, e.g. `/volume1/docker/repo-tracker`
(File Station upload, `git clone` over SSH, or a Synology Drive sync).

## 2. Create the project

Container Manager → **Project** → **Create**:

- **Project name:** `repo-tracker`
- **Path:** `/volume1/docker/repo-tracker/deploy`
- **Source:** "Use existing docker-compose.yml"

Before starting, edit the environment block (or create `deploy/.env`):

```
RT_ADMIN_PASSWORD=<a long password>
```

Start it. The first start builds the image on the NAS (a few minutes on
slower models; it needs ~1 GB free RAM while compiling). If you'd rather not
build on the NAS, build on any machine with Docker and import it:

```sh
docker buildx build --platform linux/amd64 -f deploy/Dockerfile -t repo-tracker:latest -o type=docker,dest=repo-tracker.tar .
# Container Manager → Image → Import → repo-tracker.tar, then remove the build: section from the compose file
```

(`--platform linux/arm64` for ARM models; check *Control Panel → Info Center*.)

## 3. Reach it

The UI and agent API are on port 8080. Agents only make outbound requests to
the server, so the NAS never connects to your machines.

- **Tailscale** (recommended): install the Tailscale package on the NAS and on
  your machines; use `http://<nas-name>:8080` from anywhere.
- **LAN + HTTPS:** Control Panel → Login Portal → Advanced → **Reverse Proxy**:
  source `https://repos.<your-domain>:443` → destination `http://localhost:8080`.
  No custom headers or WebSocket settings are needed (the UI uses Server-Sent
  Events). Raise the proxy read timeout to at least 90 s so agent long-polls
  aren't cut off.

Tokens and the session cookie travel in every request, so use HTTPS or
Tailscale for anything beyond your own LAN.

## 4. First login, enroll machines

1. Open the UI, log in with `RT_ADMIN_PASSWORD` (if you left it empty, the
   generated password is in the container log and in the volume at `/data/admin-password`).
2. **Forges** → add GitHub and/or Gitea tokens (read-only scopes).
3. **Devices** → *New enrollment code*, then on each machine:

```sh
rt enroll https://repos.example.lan XXXX-XXXX
rt roots add ~/code
rt service install      # runs the watcher at login
```

## Data and backups

Everything lives in the `rt-data` volume (`/data` in the container):
`repo-tracker.db` (+ `-wal`/`-shm`), `secret.key` (encrypts forge tokens), and
`admin-password` if generated. Back up the volume with Hyper Backup, or
snapshot the share. **Keep `secret.key` with the database**: without it,
stored forge tokens can't be decrypted (you'd just re-enter them).

To use a shared folder instead of a named volume, replace `rt-data:/data`
with `/volume1/docker/repo-tracker/data:/data` and either `chown 65532:65532`
that folder over SSH or add `user: "0:0"` to the service.

## Optional settings via environment

Any server setting can be pinned with an `RT_<SETTING>` variable, which
overrides the value from the UI at every start:

| Variable | Purpose |
|---|---|
| `RT_NTFY_URL` | ntfy topic for push notifications |
| `RT_NOTIFY_MIN` | `alert` (default), `warn` or `info` |
| `RT_PUBLIC_URL` | Server URL used in notification links |
| `RT_WEBHOOK_SECRET` | Secret for `/hooks/github` and `/hooks/gitea` |
| `RT_CI_TOKEN` | Token for `POST /v1/ci` (see [ci.md](ci.md)) |
| `RT_FORGE_POLL_MINUTES` | Forge poll interval (default 15) |

## Updating

Pull the new source into the folder, then Container Manager → Project →
**Action → Build** (or Stop, then Start with "rebuild"). Migrations run
automatically on start; the database is backward compatible within v1.
