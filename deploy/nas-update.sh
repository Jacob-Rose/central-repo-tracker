#!/bin/sh
# Pull the newest repo-tracker image and restart only if it changed.
# DSM: Control Panel → Task Scheduler → Create → Scheduled Task → User-defined
# script, user root, every 15 minutes:
#   sh /volume1/docker/repo-tracker/nas-update.sh
# Costs one small registry request when nothing changed.
set -eu
cd "$(dirname "$0")"
FILE=compose.nas.yml
export PATH="$PATH:/usr/local/bin"   # DSM keeps docker here
if docker compose version >/dev/null 2>&1; then dc() { docker compose -f "$FILE" "$@"; }
else dc() { docker-compose -f "$FILE" "$@"; }; fi

before=$(dc images -q rtd 2>/dev/null || true)
dc pull -q rtd
dc up -d --remove-orphans rtd >/dev/null 2>&1
after=$(dc images -q rtd 2>/dev/null || true)

if [ "$before" != "$after" ]; then
  echo "$(date '+%F %T') updated repo-tracker: ${before:-none} -> $after" >> update.log
  docker image prune -f >/dev/null 2>&1 || true
fi
