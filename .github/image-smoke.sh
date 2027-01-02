#!/bin/sh
# The new server image under the compose file and .env a NAS has from v0.5.1
# (copied there by hand, so updates never change them), then under today's.
set -eu
fail() { echo "FAILED: $1" >&2; docker logs "$c" 2>&1 | tail -20 >&2 || true; exit 1; }
c=none
tmp=$(mktemp -d)
docker build -q -f deploy/Dockerfile -t stray-smoke .
git fetch -q --depth 1 origin tag v0.5.1
git show v0.5.1:deploy/compose.nas.yml >"$tmp/old.yml"
cp deploy/compose.nas.yml "$tmp/new.yml"
sed -i '/pull_policy:/d' "$tmp"/*.yml # the image is only here
printf 'RT_IMAGE=stray-smoke\nRT_ADMIN_USER=someone\nRT_ADMIN_PASSWORD=a-long-demo-password\nRT_PORT=18080\n' >"$tmp/old.env"
sed 's/^RT_/STRAY_/' "$tmp/old.env" >"$tmp/new.env"

try() { # try <compose file> <env file>
  echo "== $1 with $2"
  mkdir -p "$tmp/$1-$2"
  cp "$tmp/$1.yml" "$tmp/$1-$2/compose.yml"; cp "$tmp/$2.env" "$tmp/$1-$2/.env"
  cd "$tmp/$1-$2"
  docker compose up -d
  c=$(docker compose ps -q)
  for _ in $(seq 30); do curl -fs http://127.0.0.1:18080/healthz >/dev/null && break; sleep 0.5; done
  # Whatever the file's own health check runs has to work.
  docker inspect -f '{{range $i, $a := .Config.Healthcheck.Test}}{{if $i}}{{$a}} {{end}}{{end}}' "$c" | {
    read -r check; echo "health check: $check"; docker exec "$c" $check; } || fail "health check"
  docker exec "$c" /strayd admin list-users | grep someone || fail "the admin's name wasn't used"
  code=$(curl -s -o /dev/null -w '%{http_code}' -d username=someone -d "password=$password" http://127.0.0.1:18080/login)
  [ "$code" = 303 ] || fail "sign-in answered $code"
  [ -e data/stray.db ] || fail "the data isn't in ./data"
  docker compose down
  cd - >/dev/null
}

# Data from v0.5.3, when the database was called rtd.db, killed so that its last
# changes are only in the write-ahead log. Its own password proves it was kept.
password=the-one-from-before
c=before
mkdir -p "$tmp/old-old/data" # or Docker makes both folders, as root
docker run -d --name $c --user 0:0 -v "$tmp/old-old/data:/data" -e STRAY_ADMIN_USER=someone \
  -e STRAY_ADMIN_PASSWORD=$password ghcr.io/jacob-rose/stray:0.5.3
for _ in $(seq 30); do docker exec $c /strayd healthcheck && break; sleep 0.5; done
docker kill $c && docker rm $c
[ -s "$tmp/old-old/data/rtd.db-wal" ] || fail "this isn't an older server's data"
try old old
[ ! -e "$tmp/old-old/data/rtd.db" ] || fail "rtd.db is still there"

password=a-long-demo-password
try new old
try new new
echo "all fine"
