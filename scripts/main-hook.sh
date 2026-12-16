#!/bin/sh
# Git hook installed by `make hooks` (post-commit, post-merge): when main
# moves, remove worktrees whose branches have landed on it.
[ "$(git symbolic-ref -q --short HEAD)" = main ] || exit 0
# git hands hooks GIT_INDEX_FILE etc. for this checkout; inherited, they make
# every other worktree look dirty.
unset GIT_INDEX_FILE GIT_DIR GIT_WORK_TREE GIT_PREFIX
s="$(git rev-parse --show-toplevel)/scripts/prune-merged-worktrees.sh"
[ -x "$s" ] && "$s"
exit 0
