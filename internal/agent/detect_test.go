package agent

import (
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestAgentDetection(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	// Branch prefix.
	_, wt, _, _ := fixtures.Worktrees(t, e.root, "app")
	// Path pattern.
	main := filepath.Join(e.root, "app")
	cl := filepath.Join(e.root, "app", ".claude", "worktrees", "brave-otter")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "feature-x", cl)
	// Commit trailer on an otherwise ordinary repo.
	tr := fixtures.Clean(t, e.root, "trailer")
	fixtures.Git(t, tr, "commit", "-q", "--allow-empty", "-m", "fix\n\nCo-Authored-By: Claude Opus <noreply@anthropic.com>")
	// Marker beats everything.
	mk := fixtures.Clean(t, e.root, "marked")
	dirs, _ := gitx.ResolveDirs(ctx, mk)
	if err := WriteMarker(dirs.GitDir, Marker{Tool: "aider", Source: "mark"}); err != nil {
		t.Fatal(err)
	}
	plain := fixtures.Clean(t, e.root, "plain")
	_ = plain

	rep := e.scan(t)
	got := map[string]*proto.Agent{}
	for _, r := range rep.Results {
		if r.Snapshot != nil {
			got[r.Snapshot.Name] = r.Snapshot.Agent
		}
	}
	check := func(name, tool, source string) {
		t.Helper()
		a := got[name]
		if tool == "" {
			if a != nil {
				t.Errorf("%s: unexpected agent %+v", name, a)
			}
			return
		}
		if a == nil || a.Tool != tool || a.Source != source {
			t.Errorf("%s: got %+v, want %s via %s", name, a, tool, source)
		}
	}
	check(filepath.Base(wt), "claude", "branch-prefix")
	check("brave-otter", "claude", "path-pattern")
	check("trailer", "claude", "commit-trailer")
	check("marked", "aider", "marker")
	check("plain", "", "")
	check("app", "", "")

	// Second scan uses the trailer cache (same answer).
	rep = e.scan(t)
	for _, r := range rep.Results {
		if r.Snapshot != nil && r.Snapshot.Name == "trailer" && (r.Snapshot.Agent == nil || r.Snapshot.Agent.Tool != "claude") {
			t.Error("trailer cache lost attribution")
		}
	}
}

func TestDetectRuntime(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if m := DetectRuntime(env(map[string]string{"AI_AGENT": "claude-code_2-1-3_agent", "CLAUDE_CODE_SESSION_ID": "s1"})); m == nil || m.Tool != "claude" || m.SessionID != "s1" {
		t.Errorf("AI_AGENT: %+v", m)
	}
	if m := DetectRuntime(env(map[string]string{"CODEX_SANDBOX": "seatbelt"})); m == nil || m.Tool != "codex" {
		t.Errorf("codex: %+v", m)
	}
}

func TestRepoFile(t *testing.T) {
	e := setup(t, proto.PrivacyPaths)
	a := fixtures.Clean(t, e.root, "a")
	fixtures.Write(t, filepath.Join(a, RepoFileName), "# settings\nprivacy: meta  # fewer details\nname: \"Alpha\"\n")
	b := fixtures.Clean(t, e.root, "b")
	fixtures.Write(t, filepath.Join(b, RepoFileName), "privacy: stats\n") // can't raise
	c := fixtures.Clean(t, e.root, "c")
	fixtures.Write(t, filepath.Join(c, RepoFileName), "ignore: true\n")

	rep := e.scan(t)
	snaps := byName(rep)
	if s := snaps["Alpha"]; s == nil || s.Privacy != proto.PrivacyMeta {
		t.Errorf("a: %+v", s)
	}
	if s := snaps["b"]; s == nil || s.Privacy != proto.PrivacyPaths {
		t.Errorf("b raised privacy: %+v", s)
	}
	if _, ok := snaps["c"]; ok {
		t.Error("c should be ignored")
	}
}
