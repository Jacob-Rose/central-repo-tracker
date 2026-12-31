#!/bin/sh
# Remove worktrees (and their branches) that hold nothing that isn't on main.
#
# Two kinds go:
#  - landed: someone committed on the branch (its reflog has a commit, merge,
#    cherry-pick or rebase entry) and every one of its commits is on main,
#    compared by patch so cherry-picks and rebases count too, or merging it
#    would change nothing on main (a squash merge, whatever its patch became);
#  - abandoned: an agent branch (t3/*, claude/*, codex/*) nobody committed on,
#    whose tip is already on main, untouched for STALE_HOURS (default 24).
#    That's a chat that was deleted, or never got past reading. If its thread
#    is in fact still open, T3 recreates the worktree when it's next used.
# Always kept: main's own checkout, locked worktrees, worktrees with
# uncommitted or untracked changes, and worktrees a running process is
# inside of (an agent or shell working there right now), and worktrees made by
# another OS (dual boot, shared drive): their folders can't be seen from here,
# so neither can uncommitted work in them.
#
# Usage: scripts/prune-merged-worktrees.sh [-n | -f]
#   -n: only list them; -f: remove them (`make prune-worktrees`).
#   Neither, as the git hooks from `make hooks` run it: only list them, unless
#   this clone opted in with
#     git config repo-tracker.pruneWorktrees true
# Removing a worktree deletes its git-ignored files and its local branch too.
set -u

dry=1
case "${1:-}" in
-f) dry=0 ;;
"") [ "$(git config --type=bool --get repo-tracker.pruneWorktrees 2>/dev/null)" = true ] && dry=0 ;;
esac
base=main
stale_min=$(( ${STALE_HOURS:-24} * 60 ))

git rev-parse --verify -q "$base" >/dev/null || exit 0
here=$(git rev-parse --show-toplevel)

# in_use DIR: some process has its working directory in DIR (Linux /proc;
# lsof elsewhere; neither: assume not).
in_use() {
	if [ -d /proc/self ]; then
		for c in /proc/[0-9]*/cwd; do
			t=$(readlink "$c" 2>/dev/null) || continue
			case "$t/" in "$1"/*) return 0 ;; esac
		done
		return 1
	fi
	command -v lsof >/dev/null 2>&1 || return 1
	lsof -a -d cwd -Fn 2>/dev/null | sed -n 's/^n//p' |
		awk -v d="$1/" 'index($0 "/", d) == 1 { f = 1 } END { exit !f }'
}

# foreign WT: the path belongs to another OS: no drive letter on Windows, a
# drive letter elsewhere (git may show it as <gitdir>/C:/...).
case "$(uname -s)" in
MINGW* | MSYS* | CYGWIN*) windows=1 ;;
*) windows=0 ;;
esac
foreign() {
	if [ $windows = 1 ]; then
		case "$1" in //*) return 1 ;; /*) return 0 ;; esac
	else
		case "$1" in [A-Za-z]:/* | */[A-Za-z]:/*) return 0 ;; esac
	fi
	return 1
}

# recent WT: anything at the top of the worktree or its git dir (HEAD, index,
# logs) changed within STALE_HOURS.
recent() {
	gd=$(git -C "$1" rev-parse --absolute-git-dir 2>/dev/null) || return 1
	[ -n "$(find "$1" "$gd" -maxdepth 1 -mmin "-$stale_min" 2>/dev/null | head -n 1)" ]
}

# merged_already REF: REF changed something, and merging it into main would
# change nothing: its content is there. A squash merge's patch differs from the
# branch's commits when there were several, or when main was merged in and a
# conflict resolved, so comparing patches misses it. Unsure means no: a
# conflict, a branch with no net change (its commits may have been reverted on
# purpose), or a git older than 2.38, which has no merge-tree --write-tree.
merged_already() {
	mb=$(git merge-base "$base" "$1") || return 1
	git diff --quiet "$mb" "$1" -- && return 1
	merged=$(git merge-tree --write-tree "$base" "$1" 2>/dev/null) || return 1
	[ "$merged" = "$(git rev-parse "$base^{tree}")" ]
}

git worktree list --porcelain | awk '
	/^worktree /{wt=substr($0,10); br=""; lk=0}
	/^branch /{br=substr($0,8)}
	/^locked/{lk=1}
	/^$/{if (br!="") print lk "\t" br "\t" wt; br=""}
	END{if (br!="") print lk "\t" br "\t" wt}
' | while IFS="$(printf '\t')" read -r locked ref wt; do
	br=${ref#refs/heads/}
	[ "$br" = "$base" ] && continue
	[ "$wt" = "$here" ] && continue
	[ "$locked" = 1 ] && continue
	foreign "$wt" && continue

	if git reflog show --format=%gs "$ref" -- 2>/dev/null |
		grep -Eq '^(commit|merge|cherry-pick|rebase)'; then
		# Landed: every commit on it is already on main (patch-equivalent),
		# or all of its content is.
		[ -z "$(git cherry "$base" "$ref" | grep '^+')" ] || merged_already "$ref" || continue
		why="merged"
	else
		# Never committed on: only abandoned agent worktrees, left alone a while.
		case "$br" in t3/* | claude/* | codex/*) ;; *) continue ;; esac
		git merge-base --is-ancestor "$ref" "$base" || continue
		[ -d "$wt" ] && recent "$wt" && continue
		why="abandoned"
	fi
	if [ -d "$wt" ]; then
		# No uncommitted or untracked work (and don't touch the index doing it).
		[ -n "$(git --no-optional-locks -C "$wt" status --porcelain 2>/dev/null)" ] && continue
		in_use "$wt" && continue
	fi

	if [ $dry = 1 ]; then
		echo "safe to remove (make prune-worktrees): $why $br ($wt)"
		continue
	fi
	# Also unregisters a worktree whose folder is already gone. Not `git
	# worktree prune`: that drops every one that can't be seen from here.
	if git worktree remove "$wt" 2>/dev/null; then
		git branch -D "$br" >/dev/null && echo "pruned $why worktree $br ($wt)"
	fi
done
