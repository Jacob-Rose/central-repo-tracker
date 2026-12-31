#!/bin/sh
# Git hook installed by `make hooks` as post-commit, post-merge and
# post-checkout: list worktrees whose work is on main, or remove them if this
# clone has repo-tracker.pruneWorktrees set to true.
#  - post-commit / post-merge on main: main moved, so branches may have landed;
#  - post-checkout creating a worktree (previous HEAD all zeros): a new thread
#    is starting, a good moment to sweep away abandoned ones. Without this, a
#    deleted chat that never committed would wait for the next merge.
case "$(basename "$0")" in
post-checkout)
	case "${1:-}" in *[!0]* | "") exit 0 ;; esac
	;;
*)
	[ "$(git symbolic-ref -q --short HEAD)" = main ] || exit 0
	;;
esac
# git hands hooks GIT_INDEX_FILE etc. for this checkout; inherited, they make
# every other worktree look dirty.
unset GIT_INDEX_FILE GIT_DIR GIT_WORK_TREE GIT_PREFIX
s="$(git rev-parse --show-toplevel)/scripts/prune-merged-worktrees.sh"
[ -x "$s" ] && "$s"
exit 0
