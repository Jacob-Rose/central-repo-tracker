#!/bin/sh
# Pull the newest Stray image and recreate the container if it changed.
# DSM: Control Panel → Task Scheduler → Create → Scheduled Task → User-defined
# script, user root, every 15 minutes:
#   sh /volume1/docker/repo-tracker/nas-update.sh
#
# It finds the running Stray container and updates the compose
# project it belongs to (whatever Container Manager named it and whatever
# the compose file is called), so it works however the project was created.
set -eu
export PATH="$PATH:/usr/local/bin"   # DSM keeps docker here
cd "$(dirname "$0")"
log() { echo "$(date '+%F %T') $*" | tee -a update.log; }

if docker compose version >/dev/null 2>&1; then COMPOSE="docker compose"; else COMPOSE="docker-compose"; fi

# The container running a stray image (once called repo-tracker), and its
# compose labels.
cid=$(docker ps -a --format '{{.ID}} {{.Image}}' | awk '$2 ~ /(^|\/)(stray|repo-tracker)([:@]|$)/ {print $1; exit}')
if [ -n "$cid" ]; then
  label() { docker inspect -f "{{ index .Config.Labels \"$1\" }}" "$cid" 2>/dev/null || true; }
  project=$(label com.docker.compose.project)
  workdir=$(label com.docker.compose.project.working_dir)
  files=$(label com.docker.compose.project.config_files)
  image=$(docker inspect -f '{{.Config.Image}}' "$cid")
  running=$(docker inspect -f '{{.Image}}' "$cid")
else
  project="" workdir="" files="" image="" running=""
fi

# Fall back to a compose file next to this script.
if [ -z "$files" ]; then
  for f in compose.nas.yml docker-compose.yml docker-compose.yaml compose.yaml compose.yml; do
    [ -f "$f" ] && files="$PWD/$f" && break
  done
fi
[ -n "$files" ] || { log "no Stray container and no compose file here; nothing to update"; exit 1; }
[ -n "$workdir" ] || workdir=$PWD

args=""
OLDIFS=$IFS; IFS=,
for f in $files; do args="$args -f $f"; done
IFS=$OLDIFS
[ -n "$project" ] && args="$args -p $project"

cd "$workdir"
# shellcheck disable=SC2086
$COMPOSE $args pull -q
# The image the compose file asks for now, if .env was changed since.
# shellcheck disable=SC2086
wanted=$($COMPOSE $args config --images 2>/dev/null | head -n 1 || true)
[ -n "$wanted" ] && image=$wanted
latest=""
[ -n "$image" ] && latest=$(docker image inspect -f '{{.Id}}' "$image" 2>/dev/null || true)

if [ -n "$running" ] && [ "$running" = "$latest" ]; then
  echo "$(date '+%F %T') up to date ($image)"
  exit 0
fi
# shellcheck disable=SC2086
$COMPOSE $args up -d
log "updated ${project:-stray}: ${running:-none} -> ${latest:-new}"
docker image prune -f >/dev/null 2>&1 || true
