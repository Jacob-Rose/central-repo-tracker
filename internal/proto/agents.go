package proto

import "strings"

// Branch-name conventions coding agents use. Shared by the agent (attribution
// of local checkouts) and the server (agent branches that only exist on a forge).
var branchPrefixes = []struct{ prefix, tool string }{
	{"claude/", "claude"}, {"claude-", "claude"},
	{"codex/", "codex"}, {"cursor/", "cursor"}, {"copilot/", "copilot"},
	{"devin/", "devin"}, {"jules/", "jules"}, {"gemini/", "gemini"},
	{"aider/", "aider"}, {"agent/", "agent"}, {"ai/", "agent"},
}

// AgentForBranch returns the agent a branch name suggests, or "".
func AgentForBranch(b string) string {
	b = strings.ToLower(b)
	for _, bp := range branchPrefixes {
		if strings.HasPrefix(b, bp.prefix) {
			return bp.tool
		}
	}
	return ""
}
