// Package proto defines the wire protocol between the agent (stray) and the server
// (strayd). It is the contract between the two: change it only by adding optional
// fields, or by bumping SchemaVersion. See docs/sync-design.md.
package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// SchemaVersion is the snapshot schema this build writes. The server accepts
// SchemaVersion and SchemaVersion-1.
const SchemaVersion = 1

type CheckoutKind string

const (
	KindMain            CheckoutKind = "main"
	KindLinkedWorktree  CheckoutKind = "linked-worktree"
	KindStandaloneClone CheckoutKind = "standalone-clone"
)

// Snapshot is the full current state of ONE checkout on one device. It is never
// a delta: the newest snapshot (by outbox seq) simply replaces the previous one.
//
// All timestamps are Unix seconds on the agent's clock; the server corrects
// them for clock skew.
type Snapshot struct {
	Schema      int          `json:"schema"`
	CheckoutKey string       `json:"checkout_key"`
	Kind        CheckoutKind `json:"kind"`
	ParentKey   string       `json:"parent_key,omitempty"`
	Privacy     PrivacyLevel `json:"privacy"`
	// Name is the checkout directory's base name. DisplayPath is the path with
	// the home directory shown as "~" (or just Name when the user hides paths).
	Name        string `json:"name"`
	DisplayPath string `json:"display_path,omitempty"`
	// SharedKey is the same on every device that uses this very folder (on a
	// marked drive: a dual boot, a drive that moves around). Opaque.
	SharedKey string `json:"shared_key,omitempty"`

	RepoHints RepoHints `json:"repo_hints"`
	Head      Head      `json:"head"`
	Upstream  *Upstream `json:"upstream,omitempty"`
	Counts    Counts    `json:"counts"`
	Op        string    `json:"op,omitempty"`        // merge|rebase|cherry-pick|revert|bisect
	OpBranch  string    `json:"op_branch,omitempty"` // branch being rebased (HEAD is detached meanwhile)
	Stash     *Stash    `json:"stash,omitempty"`
	Worktree  *Worktree `json:"worktree,omitempty"`
	Agent     *Agent    `json:"agent,omitempty"`

	// Files is present only at PrivacyPaths and above.
	Files     []FileEntry `json:"files,omitempty"`
	Truncated bool        `json:"truncated,omitempty"`

	DirtySince int64  `json:"dirty_since,omitempty"` // 0 = clean
	Error      string `json:"error,omitempty"`       // collection failed; state is last-known

	// Volatile fields: excluded from StateHash so "nothing changed" costs nothing.
	LastActivity int64 `json:"last_activity,omitempty"`
	ObservedAt   int64 `json:"observed_at"`
}

type RepoHints struct {
	RootCommits []string `json:"root_commits,omitempty"` // sorted
	Remotes     []Remote `json:"remotes,omitempty"`      // sorted by name
	// History summarizes HEAD's recent first-parent history. The server uses
	// it to join copies of one project whose names and hosts differ,
	// including a copy far behind the other.
	History *History `json:"history,omitempty"`
}

// Remote is a configured git remote with its URL normalized to host/owner/name.
type Remote struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type Head struct {
	Branch   string `json:"branch,omitempty"`
	OID      string `json:"oid,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Unborn   bool   `json:"unborn,omitempty"`
}

type Upstream struct {
	Ref    string `json:"ref"`              // short, e.g. "origin/main"
	Remote string `json:"remote,omitempty"` // remote name, e.g. "origin"
	Branch string `json:"branch,omitempty"` // branch on the remote, e.g. "main"
	OID    string `json:"oid,omitempty"`    // remote-tracking ref OID as last fetched
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	Gone   bool   `json:"gone,omitempty"`
}

type Counts struct {
	Staged     int `json:"staged"`
	Unstaged   int `json:"unstaged"`
	Untracked  int `json:"untracked"`
	Conflicted int `json:"conflicted"`
	Redacted   int `json:"redacted,omitempty"` // dirty paths hidden by the deny list
}

func (c Counts) Dirty() bool {
	return c.Staged+c.Unstaged+c.Untracked+c.Conflicted+c.Redacted > 0
}

type Stash struct {
	Count    int   `json:"count"`
	OldestAt int64 `json:"oldest_at,omitempty"`
}

type Worktree struct {
	Name      string `json:"name,omitempty"`
	Locked    bool   `json:"locked,omitempty"`
	Prunable  bool   `json:"prunable,omitempty"`
	Missing   bool   `json:"missing,omitempty"`
	Ephemeral bool   `json:"ephemeral,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

type Agent struct {
	Tool       string `json:"tool"`
	Confidence string `json:"confidence"` // high|medium|low
	Source     string `json:"source"`     // marker|hook-process|path-pattern|branch-prefix|commit-trailer
	SessionID  string `json:"session_id,omitempty"`
}

// FileEntry is one dirty path. Path may be an HMAC (see sync-design §3) when
// path hashing is on.
type FileEntry struct {
	Path    string `json:"path"`
	XY      string `json:"xy"`                // porcelain v2 status codes, e.g. ".M", "A.", "??", "UU"
	Added   *int   `json:"added,omitempty"`   // PrivacyStats only; nil for binary
	Deleted *int   `json:"deleted,omitempty"` // PrivacyStats only; nil for binary
}

// Normalize puts the snapshot in canonical form (sorted slices) so that equal
// states always serialize to identical bytes.
func (s *Snapshot) Normalize() {
	slices.Sort(s.RepoHints.RootCommits)
	s.RepoHints.RootCommits = slices.Compact(s.RepoHints.RootCommits)
	slices.SortFunc(s.RepoHints.Remotes, func(a, b Remote) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(s.Files, func(a, b FileEntry) int { return strings.Compare(a.Path, b.Path) })
}

// StateHash is SHA-256 over the canonical JSON of the snapshot, excluding the
// volatile fields. If it matches the last sent hash, nothing is uploaded.
func (s Snapshot) StateHash() (string, error) {
	// s is a copy, but its slices share backing arrays with the caller's; clone
	// before sorting so hashing never reorders the caller's data.
	s.RepoHints.RootCommits = slices.Clone(s.RepoHints.RootCommits)
	s.RepoHints.Remotes = slices.Clone(s.RepoHints.Remotes)
	s.Files = slices.Clone(s.Files)
	s.Normalize()
	s.ObservedAt = 0
	s.LastActivity = 0
	b, err := json.Marshal(s) // struct field order is fixed; slices are sorted above
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Validate checks invariants the server relies on.
func (s Snapshot) Validate() error {
	switch {
	case s.Schema < SchemaVersion-1 || s.Schema > SchemaVersion:
		return fmt.Errorf("unsupported schema %d", s.Schema)
	case s.CheckoutKey == "":
		return fmt.Errorf("missing checkout_key")
	case s.Privacy == PrivacyOff:
		return fmt.Errorf("privacy=off snapshots must never be sent")
	case s.Privacy < PrivacyPaths && len(s.Files) > 0:
		return fmt.Errorf("files present at privacy %s", s.Privacy)
	case s.Kind == KindLinkedWorktree && s.ParentKey == "":
		return fmt.Errorf("linked worktree without parent_key")
	}
	if s.Privacy < PrivacyStats {
		for _, f := range s.Files {
			if f.Added != nil || f.Deleted != nil {
				return fmt.Errorf("diffstat present at privacy %s", s.Privacy)
			}
		}
	}
	return nil
}
