#!/bin/sh
# What an older install goes through, for real: rt with its service and hooks
# running, then today's installer (which renames it to stray and moves those
# over), then uninstall, after which nothing may be left. For CI's throwaway
# machines: it uses the real home.
set -eu
[ -n "${CI:-}" ] || { echo "only meant for CI: it would uninstall your own stray" >&2; exit 1; }
fail() { echo "FAILED: $1" >&2; exit 1; }
os=$(uname -s) ext="" alias=stray py=python3
dir="$HOME/rt-smoke"
case "$os" in MINGW*|MSYS*)
  os=Windows ext=.exe alias=stray.cmd py=python
  dir="$(cygpath -m "$HOME")/rt-smoke" # C:/…, which both the shell and Windows programs read
  export MSYS_NO_PATHCONV=1 ;;         # or schtasks' /TN would become a path
esac
running() { # running <program>: is its daemon up?
  if [ $os = Windows ]; then tasklist | grep -iq "^$(basename "$1")"; else pgrep -f "^$1 daemon" >/dev/null; fi
}
hooks() { git config --global --get-regexp '^hook\.repo-tracker-'; }

echo "== an older install"
mkdir -p "$dir/bin" "$dir/release"
rt="$dir/bin/rt$ext" stray="$dir/bin/stray$ext"
go build -o "$rt" ./cmd/stray
"$rt" version
"$dir/bin/$alias" version | grep "^stray " || fail "no working stray command"
! "$dir/bin/$alias" nonsense 2>/dev/null || fail "stray hides failures"
git init -q "$dir/code/repo"
"$rt" add "$dir/code" -y
"$rt" hooks install
"$rt" service install
sleep 5
"$rt" service status
running "$rt" || fail "the daemon never started"

echo "== the installer over it"
release() { # release <program> <name>: serve it under the name a release gives it
  rm -f "$dir"/release/*
  "$py" - "$1" "$dir/release" "$2" "_$(go env GOOS)_$(go env GOARCH)" <<'PY'
import hashlib, os, sys, tarfile, zipfile
exe, out, name, asset = sys.argv[1:]
asset = name + asset
if exe.endswith(".exe"):
    asset += ".zip"
    with zipfile.ZipFile(os.path.join(out, asset), "w") as z: z.write(exe, name + ".exe")
else:
    asset += ".tar.gz"
    with tarfile.open(os.path.join(out, asset), "w:gz") as t: t.add(exe, name)
with open(os.path.join(out, asset), "rb") as f: sum = hashlib.sha256(f.read()).hexdigest()
with open(os.path.join(out, "checksums.txt"), "w", newline="\n") as f: f.write(f"{sum}  {asset}\n")
PY
}
release "$rt" rt
"$py" -m http.server 8765 --bind 127.0.0.1 --directory "$dir/release" >/dev/null 2>&1 &
web=$!
trap 'kill $web 2>/dev/null || true' EXIT
sleep 2
export STRAY_INSTALL_DIR="$dir/bin" STRAY_DOWNLOAD_BASE=http://127.0.0.1:8765
install() {
  if [ $os = Windows ]; then powershell -NoProfile -ExecutionPolicy Bypass -File install.ps1 </dev/null; else sh install.sh </dev/null; fi
}
install
sleep 5
[ -f "$stray" ] && [ ! -L "$stray" ] || fail "no stray program"
[ ! -e "$rt" ] || fail "rt is still there"
ls -la "$dir/bin"
[ "$(ls -A "$dir/bin")" = "stray$ext" ] || fail "more than stray in the folder"
hooks | grep command | grep -q stray || fail "the hooks weren't moved"
! hooks | grep command | grep -qE 'bin.rt' || fail "a hook still runs rt"
git -C "$dir/code/repo" -c user.name=ci -c user.email=ci@example.invalid commit -q --allow-empty -m test || fail "commit with hooks"
running "$stray" || fail "the daemon didn't come back as stray"
! running "$rt" || fail "a daemon still runs rt"
"$stray" service status

echo "== the installer again, from a release that says stray"
release "$stray" stray
install
sleep 2
"$stray" version | grep "^stray " || fail "reinstall broke it"

echo "== uninstall"
"$stray" uninstall -y --purge || fail "uninstall reported a failure"
[ ! -e "$stray" ] || fail "left $stray"
! hooks || fail "left git hooks"
! running "$stray" || fail "left the daemon"
case $os in
Linux)
  for f in "$HOME/.config/systemd/user/repo-tracker.service" "$HOME/.local/state/repo-tracker"; do [ ! -e "$f" ] || fail "left $f"; done ;;
Darwin)
  ! launchctl print "gui/$(id -u)/dev.repo-tracker.agent" >/dev/null 2>&1 || fail "left the launchd job"
  for f in "$HOME/Library/LaunchAgents/dev.repo-tracker.agent.plist" "$HOME/Library/Logs/repo-tracker.log" \
           "$HOME/Library/Application Support/repo-tracker"; do [ ! -e "$f" ] || fail "left $f"; done ;;
Windows)
  ! schtasks /Query /TN repo-tracker >/dev/null 2>&1 || fail "left the scheduled task"
  for f in "$APPDATA/repo-tracker" "$LOCALAPPDATA/repo-tracker"; do [ ! -e "$f" ] || fail "left $f"; done
  sleep 5 # the moved program is deleted once it has exited
  ! ls -d "$TEMP"/rt-uninstall-* 2>/dev/null || fail "left the moved program" ;;
esac
echo "nothing left behind"
