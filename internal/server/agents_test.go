package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestAgentsPage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	d := h.device("laptop", proto.PrivacyMeta)
	fixtures.Worktrees(t, d.root, "app")
	d.sync(t)

	if n := h.count(`SELECT COUNT(*) FROM checkouts WHERE agent_tool = 'claude'`); n != 1 {
		t.Fatalf("claude worktrees: %d", n)
	}
	ff.branches["main"] = "aaa"
	ff.branches["codex/refactor"] = "bbb"
	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	h.srv.syncAccountLogged(context.Background(), gh)

	page := h.get(h.login(), "/agents")
	for _, want := range []string{"Needs you", "claude/fix-login", "Only on a forge", "codex/refactor"} {
		if !strings.Contains(page, want) {
			t.Errorf("agents page missing %q", want)
		}
	}
	if _, forgeOnly, _ := strings.Cut(page, "Only on a forge"); strings.Contains(forgeOnly, ">main<") {
		t.Error("non-agent forge branch listed")
	}
}
