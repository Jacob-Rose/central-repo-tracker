# repo-tracker

Tracks every repo you own across forges (GitHub, Gitea/Forgejo) and across every
machine you work on, including uncommitted, staged, stashed and unpushed work and
agent worktrees. Privacy comes first: by default only metadata leaves a machine.

- Plan: [PLAN.md](PLAN.md)
- Sync and watcher design: [docs/sync-design.md](docs/sync-design.md)

## Layout

| Path | What |
|---|---|
| `cmd/rt` | Agent + CLI, installed on every machine (Go, no cgo) |
| `cmd/rtd` | Server |
| `internal/proto` | Wire protocol: snapshot schema v1, request/response types. The contract between `rt` and `rtd` |
| `internal/server` | HTTP handlers, embedded SQL migrations, placeholder web UI |
| `deploy/` | Dockerfile + docker-compose (server + Postgres 18) |

## Develop

```sh
make            # fmt, vet, test, build → bin/rt, bin/rtd
make cross      # check every shipped OS/arch builds without cgo
RT_TEST_DATABASE_URL=postgres://… go test ./...   # also runs the DB tests (wipes that DB)
```

## Run the server

```sh
cp deploy/.env.example deploy/.env   # set RT_DB_PASSWORD
make up                              # docker compose up -d --build
curl localhost:8080/healthz
```
