#!/usr/bin/env bash
# multiuser-demo.sh: try accounts and the People section on one machine.
# Builds this checkout, starts a server with throwaway data and two agents,
# one for each of two users with a clone of the same project. Ctrl-C stops
# and deletes everything. See docs/multi-user.md.
#
#   scripts/multiuser-demo.sh          then open http://127.0.0.1:18090
#   DEMO_ADDR=0.0.0.0:8080 …           listen somewhere else
#   DEMO_ONCE=1 …                      check that it works, then stop
set -euo pipefail

cd "$(dirname "$0")/.."
addr=${DEMO_ADDR:-127.0.0.1:18090}
url=http://127.0.0.1:${addr##*:}
adminpw=demo-admin-password
pw=demo-member-password
tmp=$(mktemp -d)
pids=()
cleanup() {
	[ ${#pids[@]} -eq 0 ] || kill "${pids[@]}" 2>/dev/null || true
	wait 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

export CGO_ENABLED=0 GIT_CONFIG_GLOBAL="$tmp/gitconfig"
go build -buildvcs=false -o "$tmp/stray" ./cmd/stray
go build -buildvcs=false -o "$tmp/strayd" ./cmd/strayd
cd "$tmp"
git config --global user.name demo
git config --global user.email demo@example.invalid
git config --global init.defaultBranch main

STRAY_DATA="$tmp/data" STRAY_LISTEN="$addr" STRAY_OFFLINE=1 STRAY_ADMIN_PASSWORD="$adminpw" \
	STRAY_TAILSCALE_SOCKET=/nonexistent "$tmp/strayd" >"$tmp/strayd.log" 2>&1 &
pids+=($!)
for _ in $(seq 50); do
	curl -fs "$url/healthz" >/dev/null 2>&1 && break
	sleep 0.1
done
curl -fs "$url/healthz" >/dev/null || { cat "$tmp/strayd.log" >&2; exit 1; }

# A forge stand-in: the shared project and one that is only alice's.
git init -q "$tmp/seed"
git -C "$tmp/seed" commit -q --allow-empty -m "first commit"
git clone -q --bare "$tmp/seed" "$tmp/proj.git"
git clone -q --bare "$tmp/seed" "$tmp/diary.git"

shown() { sed -n 's/.*<pre class="copy">\([^<]*\)<\/pre>.*/\1/p' | head -n 1; }
admin() { curl -fsS -b "$tmp/admin" -c "$tmp/admin" "$@"; }
admin -o /dev/null -d username=admin --data-urlencode "password=$adminpw" "$url/login"

id=1
for who in alice bob; do
	id=$((id + 1))
	link=$(admin -d "username=$who&role=member" "$url/admin/users" | shown)
	curl -fsS -c "$tmp/$who" -o /dev/null --data-urlencode "password=$pw" --data-urlencode "again=$pw" "$link"
	code=$(admin -X POST "$url/admin/users/$id/enroll-code" | shown | awk '{print $NF}')
	mkdir -p "$tmp/$who"-code
	git clone -q "$tmp/proj.git" "$tmp/$who-code/proj"
	# The same remote URL is what makes two clones one project.
	git -C "$tmp/$who-code/proj" remote add hub git@github.com:demo/proj.git
	git -C "$tmp/$who-code/proj" switch -qc "feat/$who"
	git -C "$tmp/$who-code/proj" commit -q --allow-empty -m "work by $who"
	echo wip >"$tmp/$who-code/proj/$who.txt"
	[ "$who" = bob ] || git clone -q "$tmp/diary.git" "$tmp/alice-code/diary"
	(
		export STRAY_HOME="$tmp/stray-$who"
		"$tmp/stray" enroll "$url" "$code"
		"$tmp/stray" add "$tmp/$who-code" -y
		cd "$tmp/$who-code/proj" && "$tmp/stray" mark "$([ "$who" = alice ] && echo claude || echo codex)"
	) >"$tmp/stray-$who.log" 2>&1 || { cat "$tmp/stray-$who.log" >&2; exit 1; }
	STRAY_HOME="$tmp/stray-$who" "$tmp/stray" daemon >>"$tmp/stray-$who.log" 2>&1 &
	pids+=($!)
done

# proj is the organization's; everyone wants to see the others.
for who in admin alice bob; do
	curl -fsS -b "$tmp/$who" -o /dev/null -d org=1 "$url/view"
done
page() { curl -fsS -b "$tmp/$1" "$url$2"; }
for _ in $(seq 100); do
	if [ -z "${shared:-}" ]; then
		proj=$(page admin /repos/proj 2>/dev/null | sed -n 's/.*name="org_\([0-9]*\)".*/\1/p')
		[ -n "$proj" ] && admin -o /dev/null -d "org_$proj=org" "$url/sharing" && shared=1
	fi
	page bob /repos/proj 2>/dev/null | grep -q 'feat/alice' && break
	sleep 0.2
done
[ -z "${shared:-}" ] && { echo "proj never showed up" >&2; exit 1; }
page bob /repos/proj | grep -q 'feat/alice' || { echo "bob doesn't see alice on the shared project" >&2; exit 1; }
if page bob / | grep -q diary; then echo "bob sees alice's own project" >&2; exit 1; fi
page alice / | grep -q diary || { echo "alice doesn't see her own project" >&2; exit 1; }
echo "checked: both see each other on proj; only alice sees diary"

curl -fsS -b "$tmp/alice" -o /dev/null -d "note=for the whole team" "$url/repos/diary/request"
page admin /admin | grep -q 'for the whole team' || { echo "alice's request didn't reach the admin" >&2; exit 1; }
for _ in $(seq 50); do
	page bob /agents | grep -q 'alice/' && break
	sleep 0.2
done
page bob /agents | grep -q 'alice/' || { echo "bob doesn't see alice's agent" >&2; exit 1; }

if [ -n "${DEMO_ONCE:-}" ]; then
	[ -z "${DEMO_SAVE:-}" ] || for p in "alice /" "alice /agents" "alice /repos/proj" "alice /account" "alice /sharing" "admin /sharing" "admin /admin" "admin /admin/users/2" "admin /repos/proj"; do
		page "${p% *}" "${p#* }" >"$DEMO_SAVE/$(echo "$p" | tr ' /' '__').html"
	done
	exit 0
fi
cat <<EOF

$url   (use a private window per user)
  admin  $adminpw
  alice  $pw
  bob    $pw
Clones: $tmp/alice-code and $tmp/bob-code
Ctrl-C stops and deletes all of it.
EOF
wait
