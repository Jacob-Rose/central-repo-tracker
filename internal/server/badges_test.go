package server

import (
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestBadgeTooltips(t *testing.T) {
	c := &Checkout{Status: "live", DeviceName: "desk", DirtySince: 1000, Base: &proto.BranchBase{Branch: "main", Ahead: 2}}
	c.Snap = proto.Snapshot{Privacy: proto.PrivacyPaths, Counts: proto.Counts{Unstaged: 1},
		Files:    []proto.FileEntry{{Path: "a.go", XY: ".M"}},
		Upstream: &proto.Upstream{Ref: "origin/fix", Remote: "origin", Gone: true}}
	title := func(text string) string {
		for _, b := range c.Badges() {
			if strings.Contains(b.Text, text) {
				return b.Title
			}
		}
		t.Fatalf("no %q badge", text)
		return ""
	}
	if got := title("1 modified"); !strings.HasPrefix(got, "uncommitted since ") || !strings.HasSuffix(got, "\nModified:\n  a.go") {
		t.Errorf("modified: %q", got)
	}
	if got := title("upstream gone"); !strings.Contains(got, "2 commits here aren't on main") || !strings.Contains(got, "git push -u origin HEAD") {
		t.Errorf("gone: %q", got)
	}
	c.Snap.Privacy, c.Snap.Files = proto.PrivacyMeta, nil
	if got := title("1 modified"); !strings.Contains(got, "on desk: stray privacy . paths") {
		t.Errorf("names not sent: %q", got)
	}
	c.Snap.Counts = proto.Counts{Redacted: 1}
	if got := title("1 hidden"); strings.Contains(got, "rt privacy") {
		t.Errorf("only hidden files, which no level names: %q", got)
	}
}
