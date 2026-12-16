#!/bin/sh
# Remove worktrees (and their branches) whose work has landed on main.
#
# A branch counts as landed when someone committed on it (its reflog has a
# commit, merge, cherry-pick or rebase entry) and every one of its commits is
# on main, compared by patch so cherry-picks and rebases count too. Branches
# nobody has committed on yet are kept, since a fresh thread's worktree sits
# exactly at main. Dirty or locked worktrees are kept.
#
# Usage: scripts/prune-merged-worktrees.sh [-n]   (-n: only print)
# Installed as post-commit/post-merge hooks by `make hooks`.
set -u

dry=0
[ "${1:-}" = "-n" ] && dry=1
base=main

git rev-parse --verify -q "$base" >/dev/null || exit 0
here=$(git rev-parse --show-toplevel)

git worktree list --porcelain | awk '
	/^worktree /{wt=substr($0,10); br=""; lk=0}
	/^branch /{br=substr($0,8)}
	/^locked/{lk=1}
	/^$/{if (br!="") print lk "\t" br "\t" wt}
	END{if (br!="") print lk "\t" br "\t" wt}
' | while IFS="$(printf '\t')" read -r locked ref wt; do
	br=${ref#refs/heads/}
	[ "$br" = "$base" ] && continue
	[ "$wt" = "$here" ] && continue
	[ "$locked" = 1 ] && continue
	# Someone has to have committed on it, or it's a fresh thread at main.
	git reflog show --format=%gs "$ref" -- 2>/dev/null |
		grep -Eq '^(commit|merge|cherry-pick|rebase)' || continue
	# Every commit on it must already be on main (patch-equivalent).
	[ -z "$(git cherry "$base" "$ref" | grep '^+')" ] || continue
	# No uncommitted or untracked work.
	[ -d "$wt" ] && [ -n "$(git -C "$wt" status --porcelain 2>/dev/null)" ] && continue

	if [ $dry = 1 ]; then
		echo "would remove $br ($wt)"
		continue
	fi
	if git worktree remove "$wt" 2>/dev/null || [ ! -d "$wt" ]; then
		git worktree prune
		git branch -D "$br" >/dev/null && echo "pruned merged worktree $br ($wt)"
	fi
done
