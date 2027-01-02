#!/bin/sh
# stray-debug.sh: read-only debugging of a live Stray server, and replay
# of its (sanitized) data on a local build. See docs/debug-access.md.
#
#   STRAY_URL=https://repos.example.lan STRAY_READ_TOKEN=stray_r_… scripts/stray-debug.sh <command>
#
# Unset, they are read from ~/.config/stray/debug-url and debug-token
# (one line each), so every checkout on a machine shares them.
#
# Commands:
#   repos [k=v…]     every project, summed up             (q=app, remote=<git url>)
#   repo <id|slug>    one project: copies, branches, pull requests, issues, attention
#   checkouts [k=v…] every copy and worktree              (unpushed=1 device=laptop)
#   attention [k=v…] what needs a look
#   activity [k=v…]  what changed, the last day           (since=7d)
#   status            pretty-print /api/v1/status
#   export [repo-id]  save /api/v1/export to ./debug/export-<ts>.json
#   explain <repo-id> pretty-print /api/v1/repos/<id>/explain
#   logs [since]      print recent server logs (since: unix seconds; LEVEL=warn to filter)
#   pull-db           save the sanitized database to ./debug/stray.db
#   replay            run this checkout's strayd on a copy of ./debug/stray.db at
#                     http://127.0.0.1:18080 (user "admin", password "local", offline mode)
set -eu

cd "$(git rev-parse --show-toplevel)"
mkdir -p debug

conf=${XDG_CONFIG_HOME:-$HOME/.config}/stray
[ -d "$conf" ] || conf=${conf%/stray}/repo-tracker # its old name

need_server() {
	STRAY_URL=${STRAY_URL:-${RT_URL:-}} STRAY_READ_TOKEN=${STRAY_READ_TOKEN:-${RT_READ_TOKEN:-}} # the old names
	[ -n "${STRAY_URL:-}" ] || [ ! -r "$conf/debug-url" ] || STRAY_URL=$(tr -d '[:space:]' <"$conf/debug-url")
	[ -n "${STRAY_READ_TOKEN:-}" ] || [ ! -r "$conf/debug-token" ] || STRAY_READ_TOKEN=$(tr -d '[:space:]' <"$conf/debug-token")
	: "${STRAY_URL:?set STRAY_URL to the server, e.g. https://repos.example.lan}"
	: "${STRAY_READ_TOKEN:?set STRAY_READ_TOKEN to a read-only token (Account → Read-only access)}"
}

# get PATH [curl args…]: authenticated GET; the token goes in a header read
# from stdin so it never shows up in the process list.
get() {
	p=$1
	shift
	printf 'Authorization: Bearer %s\n' "$STRAY_READ_TOKEN" |
		curl -fsS --proto '=http,https' -H @- "$@" "${STRAY_URL%/}$p"
}

pretty() {
	if command -v jq >/dev/null 2>&1; then jq .; else python3 -m json.tool; fi
}

cmd=${1:-help}
[ $# -gt 0 ] && shift
case $cmd in
repos | checkouts | attention | activity)
	need_server
	# Each argument is one key=value.
	n=$#
	while [ "$n" -gt 0 ]; do
		set -- "$@" --data-urlencode "$1"
		shift
		n=$((n - 1))
	done
	get "/api/v1/$cmd" -G "$@" | pretty
	;;
repo)
	need_server
	: "${1:?usage: stray-debug.sh repo <id|slug>}"
	get "/api/v1/repos/$1" | pretty
	;;
status)
	need_server
	get /api/v1/status | pretty
	;;
export)
	need_server
	q=
	[ -n "${1:-}" ] && q="?repo=$1"
	out="debug/export-$(date +%Y%m%d-%H%M%S)${1:+-repo$1}.json"
	get "/api/v1/export$q" -o "$out"
	echo "$out"
	;;
explain)
	need_server
	: "${1:?usage: stray-debug.sh explain <repo-id>}"
	get "/api/v1/repos/$1/explain" | pretty
	;;
logs)
	need_server
	get "/api/v1/logs?since=${1:-0}&level=${LEVEL:-debug}&limit=${LIMIT:-5000}" | pretty
	;;
pull-db)
	need_server
	get /api/v1/export/db -o debug/stray.db.part
	mv debug/stray.db.part debug/stray.db
	echo "debug/stray.db ($(wc -c <debug/stray.db) bytes)"
	;;
replay)
	[ -f debug/stray.db ] || { echo "no debug/stray.db: run pull-db first" >&2; exit 1; }
	rm -rf debug/replay
	mkdir -p debug/replay
	cp debug/stray.db debug/replay/stray.db
	go build -o debug/strayd ./cmd/strayd
	echo "replay: http://127.0.0.1:18080 (admin / local), offline; Ctrl-C to stop"
	STRAY_DATA=./debug/replay STRAY_LISTEN=127.0.0.1:18080 STRAY_OFFLINE=1 STRAY_ADMIN_PASSWORD=local \
		STRAY_TAILSCALE_SOCKET=/nonexistent exec ./debug/strayd
	;;
*)
	sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'
	[ "$cmd" = help ] || exit 2
	;;
esac
