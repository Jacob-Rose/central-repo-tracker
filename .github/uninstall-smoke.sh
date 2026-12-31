#!/bin/sh
# Installs rt's real service and hooks for this user, uninstalls, and checks
# that nothing is left. For CI's throwaway machines: it uses the real home.
set -eu
[ -n "${CI:-}" ] || { echo "only meant for CI: it would uninstall your own rt" >&2; exit 1; }
ext=""
dir="$HOME/rt-smoke"
case "$(uname -s)" in MINGW*|MSYS*)
  ext=.exe
  dir="$(cygpath -m "$HOME")/rt-smoke" # C:/…, which both the shell and Windows programs read
  export MSYS_NO_PATHCONV=1 ;;         # or schtasks' /TN would become a path
esac
mkdir -p "$dir/bin"
rt="$dir/bin/rt$ext"
go build -o "$rt" ./cmd/rt
git init -q "$dir/code/repo"
"$rt" add "$dir/code" -y
"$rt" hooks install
"$rt" service install
sleep 5
"$rt" service status
case "$(uname -s)" in
MINGW*|MSYS*) tasklist | grep -i '^rt\.exe' ;;
*) pgrep -f "$rt" ;;
esac || { echo "the daemon never started" >&2; exit 1; }
"$rt" uninstall -y --purge

fail() { echo "left behind: $1" >&2; exit 1; }
[ ! -e "$rt" ] || fail "$rt"
! git config --global --get-regexp '^hook\.repo-tracker-' || fail "git hooks"
case "$(uname -s)" in
Darwin)
  ! launchctl print "gui/$(id -u)/dev.repo-tracker.agent" >/dev/null 2>&1 || fail "launchd job"
  ! pgrep -f "$rt" || fail "daemon process"
  for f in "$HOME/Library/LaunchAgents/dev.repo-tracker.agent.plist" "$HOME/Library/Logs/repo-tracker.log" \
           "$HOME/Library/Application Support/repo-tracker"; do [ ! -e "$f" ] || fail "$f"; done ;;
MINGW*|MSYS*)
  ! schtasks /Query /TN repo-tracker >/dev/null 2>&1 || fail "scheduled task"
  ! tasklist | grep -i '^rt\.exe' || fail "daemon process"
  for f in "$APPDATA/repo-tracker" "$LOCALAPPDATA/repo-tracker"; do [ ! -e "$f" ] || fail "$f"; done
  sleep 5 # the moved rt.exe is deleted once it has exited
  ! ls -d "$TEMP"/rt-uninstall-* 2>/dev/null || fail "moved rt.exe" ;;
esac
echo "nothing left behind"
