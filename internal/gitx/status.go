package gitx

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Status is the parsed result of `git status --porcelain=v2 -z --branch --show-stash`.
type Status struct {
	OID      string // "" when unborn
	Branch   string // "" when detached
	Detached bool
	Unborn   bool

	Upstream     string
	HasAB        bool // false with an upstream means the upstream is gone
	Ahead        int
	Behind       int
	StashEntries int

	Entries []Entry
}

type EntryKind byte

const (
	EntryChanged   EntryKind = '1'
	EntryRenamed   EntryKind = '2'
	EntryUnmerged  EntryKind = 'u'
	EntryUntracked EntryKind = '?'
	EntryIgnored   EntryKind = '!'
)

type Entry struct {
	Kind      EntryKind
	XY        string // two status chars; "??" for untracked
	Submodule bool
	Path      string
	OrigPath  string // renames/copies only
}

func (e Entry) Staged() bool {
	return (e.Kind == EntryChanged || e.Kind == EntryRenamed) && e.XY[0] != '.'
}

func (e Entry) Unstaged() bool {
	return (e.Kind == EntryChanged || e.Kind == EntryRenamed) && e.XY[1] != '.'
}

func (e Entry) Conflicted() bool { return e.Kind == EntryUnmerged }
func (e Entry) Untracked() bool  { return e.Kind == EntryUntracked }

// GetStatus runs status in a worktree.
func GetStatus(ctx context.Context, dir string) (*Status, error) {
	out, err := Run(ctx, dir, statusArgs...)
	if err != nil {
		return nil, err
	}
	return ParseStatus(out)
}

var statusArgs = []string{"status", "--porcelain=v2", "-z", "--branch", "--show-stash",
	"--untracked-files=all", "--ignore-submodules=dirty"}

// GetStatusVia is GetStatus reading (and refreshing) index, a private copy of
// the worktree's index, in its place. The repository isn't written to: the
// only lock git takes here is on the copy.
func GetStatusVia(ctx context.Context, dir, index string) (*Status, error) {
	opts := []string{
		"-c", "core.splitIndex=false", // would put its shared half in the git dir
		"-c", "core.hooksPath=" + index + ".nohooks", // no post-index-change for the copy
	}
	out, err := run(ctx, dir, []string{"GIT_OPTIONAL_LOCKS=1", "GIT_INDEX_FILE=" + index}, opts, statusArgs...)
	if err != nil {
		return nil, err
	}
	return ParseStatus(out)
}

// ParseStatus parses porcelain v2 -z output.
func ParseStatus(out []byte) (*Status, error) {
	s := &Status{}
	recs := bytes.Split(out, []byte{0})
	for i := 0; i < len(recs); i++ {
		rec := string(recs[i])
		if rec == "" {
			continue
		}
		switch rec[0] {
		case '#':
			if err := s.header(rec); err != nil {
				return nil, err
			}
		case '1':
			f := strings.SplitN(rec, " ", 9)
			if len(f) != 9 {
				return nil, fmt.Errorf("status: bad type-1 record %q", rec)
			}
			s.Entries = append(s.Entries, Entry{Kind: EntryChanged, XY: f[1], Submodule: f[2][0] == 'S', Path: f[8]})
		case '2':
			f := strings.SplitN(rec, " ", 10)
			if len(f) != 10 || i+1 >= len(recs) {
				return nil, fmt.Errorf("status: bad type-2 record %q", rec)
			}
			i++ // the original path is the next NUL-separated field
			s.Entries = append(s.Entries, Entry{Kind: EntryRenamed, XY: f[1], Submodule: f[2][0] == 'S', Path: f[9], OrigPath: string(recs[i])})
		case 'u':
			f := strings.SplitN(rec, " ", 11)
			if len(f) != 11 {
				return nil, fmt.Errorf("status: bad unmerged record %q", rec)
			}
			s.Entries = append(s.Entries, Entry{Kind: EntryUnmerged, XY: f[1], Submodule: f[2][0] == 'S', Path: f[10]})
		case '?':
			s.Entries = append(s.Entries, Entry{Kind: EntryUntracked, XY: "??", Path: strings.TrimPrefix(rec, "? ")})
		case '!':
			s.Entries = append(s.Entries, Entry{Kind: EntryIgnored, XY: "!!", Path: strings.TrimPrefix(rec, "! ")})
		default:
			return nil, fmt.Errorf("status: unknown record %q", rec)
		}
	}
	return s, nil
}

func (s *Status) header(rec string) error {
	f := strings.Fields(rec)
	if len(f) < 3 {
		return nil
	}
	switch f[1] {
	case "branch.oid":
		if f[2] == "(initial)" {
			s.Unborn = true
		} else {
			s.OID = f[2]
		}
	case "branch.head":
		if f[2] == "(detached)" {
			s.Detached = true
		} else {
			s.Branch = f[2]
		}
	case "branch.upstream":
		s.Upstream = f[2]
	case "branch.ab":
		if len(f) != 4 {
			return fmt.Errorf("status: bad branch.ab %q", rec)
		}
		a, err1 := strconv.Atoi(strings.TrimPrefix(f[2], "+"))
		b, err2 := strconv.Atoi(strings.TrimPrefix(f[3], "-"))
		if err1 != nil || err2 != nil {
			return fmt.Errorf("status: bad branch.ab %q", rec)
		}
		s.HasAB, s.Ahead, s.Behind = true, a, b
	case "stash":
		n, err := strconv.Atoi(f[2])
		if err != nil {
			return fmt.Errorf("status: bad stash %q", rec)
		}
		s.StashEntries = n
	}
	return nil
}
