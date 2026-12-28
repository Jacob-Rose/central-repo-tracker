package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// deny makes dir unreadable until the test ends. Mode 0o100 mimics a folder
// that can't be listed though paths inside it still resolve.
func deny(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

// Keeping the checkouts of an unreadable folder must not outlive tracking it:
// once its root is removed or its privacy is off, they leave the server.
func TestDeniedFolderWithdrawnWhenUntracked(t *testing.T) {
	untrack := map[string]func(t *testing.T, st *Store, dir string){
		"root removed": func(t *testing.T, st *Store, dir string) {
			if ok, err := st.RemoveRoot(dir); err != nil || !ok {
				t.Fatalf("remove root: %v %v", ok, err)
			}
		},
		"root off": func(t *testing.T, st *Store, dir string) {
			if err := st.AddRoot(Root{Path: dir, Privacy: proto.PrivacyOff}); err != nil {
				t.Fatal(err)
			}
		},
		"override off": func(t *testing.T, st *Store, dir string) {
			if err := st.SetOverride(dir, proto.PrivacyOff); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, f := range untrack {
		for _, mode := range []os.FileMode{0, 0o100} {
			t.Run(name+" "+mode.String(), func(t *testing.T) {
				e := setup(t, proto.PrivacyMeta)
				other := realPath(t.TempDir())
				fixtures.Clean(t, other, "blocked")
				e.st.AddRoot(Root{Path: other, Privacy: proto.PrivacyMeta})
				key := keysByName(t, e.scan(t))["blocked"]
				_ = e.st.Ack(1 << 40)

				deny(t, other, mode)
				if rep := e.scan(t); rep.Queued != 0 {
					t.Fatalf("queued %d items while still tracked", rep.Queued)
				}
				f(t, e.st, other)
				e.scan(t)
				if tb := tombstones(t, e.st); len(tb) != 1 || tb[key] != proto.TombDeleted {
					t.Fatalf("tombstones %v, want %s deleted", tb, key)
				}
				_ = e.st.Ack(1 << 40)
				if rep := e.scan(t); rep.Queued != 0 {
					t.Errorf("withdrawn twice: %d", rep.Queued)
				}
			})
		}
	}
}

// A linked worktree outside the roots is only reachable through its main
// checkout: when that is unreadable, the worktree stays too, until the main's
// root is removed.
func TestDeniedMainKeepsItsWorktrees(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	other := realPath(t.TempDir())
	main := fixtures.Clean(t, other, "app")
	wt := filepath.Join(realPath(t.TempDir()), "app-wt")
	fixtures.Git(t, main, "worktree", "add", "-q", "-b", "side", wt)
	e.st.AddRoot(Root{Path: other, Privacy: proto.PrivacyMeta})
	if n := len(e.scan(t).Found); n != 2 {
		t.Fatalf("found %d checkouts, want 2", n)
	}
	_ = e.st.Ack(1 << 40)

	deny(t, other, 0)
	e.scan(t)
	if tb := tombstones(t, e.st); len(tb) != 0 {
		t.Fatalf("tombstones %v, want none", tb)
	}
	e.st.RemoveRoot(other)
	e.scan(t)
	if tb := tombstones(t, e.st); len(tb) != 2 {
		t.Fatalf("tombstones %v, want the main and its worktree", tb)
	}
}
