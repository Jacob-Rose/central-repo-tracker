#!/bin/sh
# What an older install goes through, for real: v0.5.3, when things were still
# called repo-tracker, with its service and hooks running, then today's installer
# (which moves all that to the name stray), then uninstall, after which nothing
# may be left. Once with the program called stray and once with its older name
# rt. For CI's throwaway machines: it uses the real home.
set -eu
[ -n "${CI:-}" ] || { echo "only meant for CI: it would uninstall your own stray" >&2; exit 1; }
fail() { echo "FAILED: $1" >&2; exit 1; }
os=$(uname -s) ext="" py=python3
dir="$HOME/stray-smoke"
case "$os" in MINGW*|MSYS*)
  os=Windows ext=.exe py=python
  dir="$(cygpath -m "$HOME")/stray-smoke" # C:/…, which both the shell and Windows programs read
  export MSYS_NO_PATHCONV=1 ;;         # or schtasks' /TN would become a path
esac
running() { # running <program>: is its daemon up?
  if [ $os = Windows ]; then tasklist | grep -iq "^$(basename "$1")"; else pgrep -f "^$1 daemon" >/dev/null; fi
}
hooks() { git config --global --get-regexp '^hook\.'; }
# gone <name> <launchd label>: nothing of the service, its log or its data is left
gone() {
  case $os in
  Linux) set -- "$HOME/.config/systemd/user/$1.service" "$HOME/.local/state/$1" ;;
  Darwin)
    ! launchctl print "gui/$(id -u)/$2" >/dev/null 2>&1 || fail "left the launchd job $2"
    set -- "$HOME/Library/LaunchAgents/$2.plist" "$HOME/Library/Logs/$1.log" "$HOME/Library/Application Support/$1" ;;
  Windows)
    ! schtasks /Query /TN "$1" >/dev/null 2>&1 || fail "left the scheduled task $1"
    set -- "$APPDATA/$1" "$LOCALAPPDATA/$1" ;;
  esac
  for f in "$@"; do [ ! -e "$f" ] || fail "left $f"; done
}

mkdir -p "$dir/bin" "$dir/release"
rt="$dir/bin/rt$ext" stray="$dir/bin/stray$ext" new="$dir/new$ext" v053="$dir/v053$ext"
go build -o "$new" ./cmd/stray
git fetch -q --depth 1 origin tag v0.5.3
git worktree add -q "$dir/src" v0.5.3
(cd "$dir/src" && go build -o "$v053" ./cmd/stray)
git init -q "$dir/code/repo"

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
"$py" -m http.server 8765 --bind 127.0.0.1 --directory "$dir/release" >/dev/null 2>&1 &
web=$!
trap 'kill $web 2>/dev/null || true' EXIT
sleep 2
export STRAY_INSTALL_DIR="$dir/bin" STRAY_DOWNLOAD_BASE=http://127.0.0.1:8765
install() {
  if [ $os = Windows ]; then powershell -NoProfile -ExecutionPolicy Bypass -File install.ps1 </dev/null; else sh install.sh </dev/null; fi
}

for old in "$stray" "$rt"; do
  echo "== an older install, $(basename "$old")"
  release "$new" rt
  cp "$v053" "$old"
  "$old" add "$dir/code" -y
  "$old" hooks install
  "$old" service install
  sleep 5
  "$old" service status
  running "$old" || fail "the daemon never started"
  hooks | grep -q repo-tracker || fail "this isn't an older install"

  echo "== the installer over it"
  install
  sleep 5
  [ -f "$stray" ] && [ ! -L "$stray" ] || fail "no stray program"
  [ ! -e "$rt" ] || fail "rt is still there"
  ls -la "$dir/bin"
  rm -f "$stray.old" # an update of a running program leaves it on Windows
  [ "$(ls -A "$dir/bin")" = "stray$ext" ] || fail "more than stray in the folder"
  hooks | grep command | grep -q stray || fail "the hooks weren't moved"
  ! hooks | grep -E 'repo-tracker|bin.rt' || fail "a hook has an old name"
  git -C "$dir/code/repo" -c user.name=ci -c user.email=ci@example.invalid commit -q --allow-empty -m test || fail "commit with hooks"
  running "$stray" || fail "the daemon didn't come back as stray"
  [ "$old" = "$stray" ] || ! running "$rt" || fail "a daemon still runs rt"
  gone repo-tracker dev.repo-tracker.agent
  "$stray" roots list | grep -q code || fail "lost the saved data"
  "$stray" service status

  echo "== the installer again, from a release that says stray"
  release "$new" stray
  install
  sleep 2
  "$stray" version | grep "^stray " || fail "reinstall broke it"
  running "$stray" || fail "reinstall stopped the daemon"

  echo "== uninstall"
  "$stray" uninstall -y --purge || fail "uninstall reported a failure"
  [ ! -e "$stray" ] || fail "left $stray"
  ! hooks || fail "left git hooks"
  ! running "$stray" || fail "left the daemon"
  gone stray dev.stray.agent
  if [ $os = Windows ]; then
    sleep 5 # the moved program is deleted once it has exited
    ! ls -d "$TEMP"/stray-uninstall-* 2>/dev/null || fail "left the moved program"
  fi
  mkdir -p "$dir/bin"
done
echo "nothing left behind"

if [ $os = Windows ]; then
  echo "== an older install in the folder the installer used to make"
  programs="$(cygpath -m "$LOCALAPPDATA")/Programs"
  user_path() { powershell -NoProfile -Command "[Environment]::GetEnvironmentVariable('Path', 'User')"; }
  mkdir -p "$programs/rt"
  cp "$v053" "$programs/rt/stray.exe"
  powershell -NoProfile -Command "[Environment]::SetEnvironmentVariable('Path', 'C:\\first;' + \$env:LOCALAPPDATA + '\\Programs\\rt;C:\\last', 'User')"
  user_path | grep -q 'first;.*Programs.rt;' || fail "couldn't set PATH"
  "$programs/rt/stray.exe" hooks install
  "$programs/rt/stray.exe" service install
  sleep 5
  (unset STRAY_INSTALL_DIR; install)
  sleep 5
  [ -f "$programs/stray/stray.exe" ] || fail "no program in the new folder"
  [ ! -e "$programs/rt" ] || { ls -la "$programs/rt"; fail "the old folder is still there"; }
  user_path | grep -q 'first;.*Programs.stray;C:.last' || { user_path; fail "PATH wasn't changed"; }
  ! hooks | grep -E 'repo-tracker|Programs.+rt.stray' || fail "a hook runs the old folder's"
  schtasks /Query /TN stray /V /FO LIST | grep -q 'Programs.stray.stray.exe' || fail "the task runs something else"
  running stray.exe || fail "the daemon didn't come back"
  gone repo-tracker ""
  "$programs/stray/stray.exe" uninstall -y --purge || fail "uninstall reported a failure"
  [ ! -e "$programs/stray" ] || fail "left the new folder"
  ! user_path | grep -q 'Programs.stray' || fail "left PATH"
  gone stray ""

  echo "== an update while the daemon isn't running"
  cp "$new" "$stray"
  "$stray" service install
  sleep 3
  schtasks /End /TN stray
  taskkill /F /IM stray.exe || true
  ! running "$stray" || fail "couldn't stop the daemon"
  "$stray" update # a development build, so this installs the latest release
  sleep 5
  running "$stray" || fail "the update left the daemon off"
  schtasks /Delete /F /TN stray
  taskkill /F /IM stray.exe
fi
