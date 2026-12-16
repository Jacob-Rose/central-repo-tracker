#!/bin/sh
# Git hook installed by `make hooks` (post-commit, post-merge): when main
# moves, remove worktrees whose branches have landed on it.
[ "$(git symbolic-ref -q --short HEAD)" = main ] || exit 0
s="$(git rev-parse --show-toplevel)/scripts/prune-merged-worktrees.sh"
[ -x "$s" ] && "$s"
exit 0
