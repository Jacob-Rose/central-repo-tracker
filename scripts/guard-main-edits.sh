#!/bin/sh
# Claude Code PreToolUse hook (Edit|Write|NotebookEdit), wired up in
# .claude/settings.json: refuse file edits in a checkout of this repository
# that has main (or stable) checked out. Threads start in the main checkout
# to read and answer; the first change moves them to their own worktree.
#
# Set STRAY_ALLOW_MAIN_EDITS=1 in the environment to allow it anyway.
[ "${STRAY_ALLOW_MAIN_EDITS:-${RT_ALLOW_MAIN_EDITS:-}}" = 1 ] && exit 0

f=$(jq -r '.tool_input.file_path // .tool_input.notebook_path // empty')
[ -n "$f" ] || exit 0

# The nearest folder that exists (a new file's folder may not yet).
d=$(dirname "$f")
while [ ! -d "$d" ]; do d=$(dirname "$d"); done

# Only this repository's checkouts are guarded.
mine=$(git -C "${CLAUDE_PROJECT_DIR:-.}" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || exit 0
theirs=$(git -C "$d" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || exit 0
[ "$mine" = "$theirs" ] || exit 0

br=$(git -C "$d" symbolic-ref -q --short HEAD 2>/dev/null) || exit 0
case "$br" in
main | stable) ;;
*) exit 0 ;;
esac

cat >&2 <<MSG
Blocked: $f is in the checkout that has $br checked out, which other threads merge into.
Before changing files, move this thread to its own worktree: call t3_worktree_handoff
(a new branch named for the change, continuationPrompt = what you were about to do),
as the last call of this turn. Outside T3, use a git worktree instead.
MSG
exit 2
