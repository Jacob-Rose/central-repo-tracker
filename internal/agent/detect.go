package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/gitx"
	"github.com/Jacob-Rose/stray/internal/proto"
)

// Agent attribution: which coding agent (if any) is working in a checkout.
// Signals, strongest first:
//
//	marker         <gitdir>/stray.json, written by `stray mark` or by the
//	               git hook when it saw an agent in its environment/ancestry
//	path-pattern   e.g. …/.claude/worktrees/<name>
//	branch-prefix  claude/…, codex/…, cursor/…
//	commit-trailer Co-Authored-By: Claude …, on commits not yet pushed

// MarkerFile lives in the per-worktree git dir, so it never shows up as an
// untracked file and disappears with the worktree.
const MarkerFile = "stray.json"

const markerTTL = 3 * 24 * 3600

type Marker struct {
	Tool      string `json:"tool"`
	SessionID string `json:"session_id,omitempty"`
	Source    string `json:"source"` // mark|hook-env|hook-process
	At        int64  `json:"at"`
}

func ReadMarker(gitDir string) *Marker {
	file := filepath.Join(gitDir, MarkerFile)
	b, err := os.ReadFile(file)
	if os.IsNotExist(err) && os.Rename(filepath.Join(gitDir, oldMarkerFile), file) == nil {
		b, err = os.ReadFile(file)
	}
	if err != nil {
		return nil
	}
	var m Marker
	if json.Unmarshal(b, &m) != nil || m.Tool == "" {
		return nil
	}
	return &m
}

func WriteMarker(gitDir string, m Marker) error {
	if m.At == 0 {
		m.At = time.Now().Unix()
	}
	b, _ := json.Marshal(m)
	tmp := filepath.Join(gitDir, MarkerFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(gitDir, oldMarkerFile))
	return os.Rename(tmp, filepath.Join(gitDir, MarkerFile))
}

var pathPatterns = []struct{ frag, tool string }{
	{"/.claude/worktrees/", "claude"},
	{"/.codex/worktrees/", "codex"},
	{"/.cursor/worktrees/", "cursor"},
	{"/conductor/workspaces/", "conductor"},
	{"/.t3/worktrees/", "t3code"},
	{"/.jules/", "jules"},
	{"/.gemini/worktrees/", "gemini"},
}

var trailerPatterns = []struct{ frag, tool string }{
	{"co-authored-by: claude", "claude"},
	{"generated with [claude code]", "claude"},
	{"co-authored-by: copilot", "copilot"},
	{"co-authored-by: codex", "codex"},
	{"co-authored-by: cursor", "cursor"},
	{"co-authored-by: gemini", "gemini"},
	{"co-authored-by: aider", "aider"},
	{"co-authored-by: devin", "devin"},
	{"co-authored-by: google-labs-jules", "jules"},
}

func matchPath(p string) string {
	p = "/" + strings.Trim(filepath.ToSlash(p), "/") + "/"
	for _, pp := range pathPatterns {
		if strings.Contains(p, pp.frag) {
			return pp.tool
		}
	}
	return ""
}

func matchBranch(b string) string { return proto.AgentForBranch(b) }

func matchTrailer(msg string) string {
	msg = strings.ToLower(msg)
	for _, tp := range trailerPatterns {
		if strings.Contains(msg, tp.frag) {
			return tp.tool
		}
	}
	return ""
}

// detectAgent fills snap.Agent. Commit trailers cost a `git log`, so they are
// only checked for branches that aren't the main line and cached per HEAD.
func (c *Collector) detectAgent(ctx context.Context, f Found, key string, dirs gitx.Dirs, snap *proto.Snapshot) {
	// In a main checkout an agent is a visitor: its marker counts while fresh.
	// A linked worktree is the agent's own, so its marker is permanent.
	if m := ReadMarker(dirs.GitDir); m != nil && (f.Kind == proto.KindLinkedWorktree || c.Now().Unix()-m.At < markerTTL) {
		snap.Agent = &proto.Agent{Tool: m.Tool, Confidence: "high", Source: "marker", SessionID: m.SessionID}
		return
	}
	if t := matchPath(f.Path); t != "" {
		snap.Agent = &proto.Agent{Tool: t, Confidence: "high", Source: "path-pattern"}
		return
	}
	if t := matchBranch(snap.Head.Branch); t != "" {
		snap.Agent = &proto.Agent{Tool: t, Confidence: "medium", Source: "branch-prefix"}
		return
	}
	if snap.Head.OID == "" || snap.Head.Unborn {
		return
	}
	cacheKey := "trailer:" + key
	if v := c.Store.Get(cacheKey); v != "" {
		oid, tool, _ := strings.Cut(v, " ")
		if oid == snap.Head.OID {
			if tool != "-" {
				snap.Agent = &proto.Agent{Tool: tool, Confidence: "medium", Source: "commit-trailer"}
			}
			return
		}
	}
	tool := "-"
	// Commits not on any remote: the work in flight. Bounded.
	if msgs, err := gitx.CommitMessages(ctx, f.Path, 30, "HEAD", "--not", "--remotes"); err == nil {
		for _, m := range msgs {
			if t := matchTrailer(m); t != "" {
				tool = t
				break
			}
		}
	}
	_ = c.Store.Set(cacheKey, snap.Head.OID+" "+tool)
	if tool != "-" {
		snap.Agent = &proto.Agent{Tool: tool, Confidence: "medium", Source: "commit-trailer"}
	}
}

// --- runtime detection (used by `stray hook` and `stray mark`) ---

// envAgents maps environment variables agents set for the commands they run.
var envAgents = []struct{ env, tool, session string }{
	{"CLAUDECODE", "claude", "CLAUDE_CODE_SESSION_ID"},
	{"CODEX_SANDBOX", "codex", ""},
	{"CODEX_HOME", "codex", ""},
	{"CURSOR_AGENT", "cursor", ""},
	{"GEMINI_CLI", "gemini", ""},
	{"AIDER_MODEL", "aider", ""},
}

var processAgents = []struct{ name, tool string }{
	{"claude", "claude"}, {"codex", "codex"}, {"cursor-agent", "cursor"},
	{"aider", "aider"}, {"gemini", "gemini"}, {"opencode", "opencode"},
	{"goose", "goose"}, {"amp", "amp"},
}

// DetectRuntime looks at the environment, then the process ancestry, for a
// coding agent. Returns nil if none.
func DetectRuntime(env func(string) string) *Marker {
	if v := env("AI_AGENT"); v != "" {
		// Emerging convention, e.g. "claude-code_2-1-3_agent".
		tool := strings.ToLower(strings.FieldsFunc(v, func(r rune) bool { return r == '_' || r == ' ' })[0])
		tool = strings.TrimSuffix(tool, "-code")
		m := &Marker{Tool: tool, Source: "hook-env"}
		if tool == "claude" {
			m.SessionID = env("CLAUDE_CODE_SESSION_ID")
		}
		return m
	}
	for _, e := range envAgents {
		if env(e.env) != "" {
			m := &Marker{Tool: e.tool, Source: "hook-env"}
			if e.session != "" {
				m.SessionID = env(e.session)
			}
			return m
		}
	}
	for _, name := range ancestry(os.Getppid(), 12) {
		n := strings.ToLower(name)
		for _, pa := range processAgents {
			if n == pa.name || strings.HasPrefix(n, pa.name+"-") || strings.HasPrefix(n, pa.name+".") {
				return &Marker{Tool: pa.tool, Source: "hook-process"}
			}
		}
	}
	return nil
}

// ancestry returns process names from pid upwards (Linux only; elsewhere the
// environment check above has to do).
func ancestry(pid, depth int) []string {
	if runtime.GOOS != "linux" {
		return nil
	}
	var names []string
	for i := 0; i < depth && pid > 1; i++ {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			break
		}
		s := string(b)
		open, close := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if open < 0 || close < open {
			break
		}
		names = append(names, s[open+1:close])
		// The comm name is truncated to 15 chars and is often "node"; the
		// script name in argv[1] tells more.
		if cl, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil {
			for _, a := range strings.Split(string(cl), "\x00")[:min(2, len(strings.Split(string(cl), "\x00")))] {
				names = append(names, filepath.Base(a))
			}
		}
		fields := strings.Fields(s[close+1:])
		if len(fields) < 2 {
			break
		}
		pid, _ = strconv.Atoi(fields[1])
	}
	return names
}
