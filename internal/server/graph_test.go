package server

import (
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func gc(oid string, at int64, parents ...string) proto.GraphCommit {
	return proto.GraphCommit{OID: strings.Repeat(oid, 8), At: at, Parents: func() []string {
		var ps []string
		for _, p := range parents {
			ps = append(ps, strings.Repeat(p, 8))
		}
		return ps
	}()}
}

func lanes(g *Graph) map[string]int {
	out := map[string]int{}
	for _, r := range g.Rows {
		out[r.OID[:1]] = (r.X - graphPad) / graphLaneW
	}
	return out
}

func TestLayoutGraph(t *testing.T) {
	// a ← b ← d (merge of b and c) on one device; a ← c on another, which
	// also has e on top of d. Joined by SHA.
	one := []proto.GraphCommit{gc("d", 40, "b", "c"), gc("b", 20, "a"), gc("c", 30, "a"), gc("a", 10)}
	two := []proto.GraphCommit{gc("e", 50, "d"), gc("d", 40, "b", "c"), gc("c", 30, "a")}
	two[2].Subject = "from two"
	g := layoutGraph([][]proto.GraphCommit{one, two}, map[string][]GraphLabel{strings.Repeat("e", 8): {{Text: "main"}}}, nil, nil, 100)

	var order string
	for _, r := range g.Rows {
		order += r.OID[:1]
	}
	if order != "edcba" {
		t.Fatalf("order %s", order)
	}
	l := lanes(g)
	if l["e"] != 0 || l["d"] != 0 || l["b"] != 0 || l["c"] != 1 || l["a"] != 0 {
		t.Fatalf("lanes %v", l)
	}
	if g.Rows[0].Labels[0].Text != "main" || g.Rows[2].Subject != "from two" || !g.Rows[1].Merge {
		t.Fatalf("rows %+v", g.Rows)
	}
	// e→d, d→b, d→c, c→a, b→a.
	if len(g.Edges) != 5 || g.Truncated {
		t.Fatalf("edges %d truncated %v", len(g.Edges), g.Truncated)
	}
	if g.Height != 5*graphRowH || g.Width != laneX(1)+graphLaneW {
		t.Fatalf("size %dx%d", g.Width, g.Height)
	}

	// A parent outside the window runs off the bottom.
	g = layoutGraph([][]proto.GraphCommit{{gc("b", 2, "a")}}, nil, nil, nil, 100)
	if !g.Truncated || len(g.Edges) != 1 || !strings.HasSuffix(g.Edges[0].D, "L8 26") {
		t.Fatalf("truncated graph %+v", g)
	}
	if layoutGraph(nil, nil, nil, nil, 100) != nil {
		t.Fatal("no graphs should be no graph")
	}
}

func TestCapGraph(t *testing.T) {
	big := make([]proto.GraphCommit, proto.MaxGraphCommits+10)
	for i := range big {
		big[i] = gc("a", int64(i))
	}
	big[0].OID = "x" // not a SHA
	big[1].Subject = strings.Repeat("s", 500)
	got := capGraph(big)
	if len(got) != proto.MaxGraphCommits-1 || len(got[0].Subject) != proto.MaxGraphSubject {
		t.Fatalf("len %d subject %d", len(got), len(got[0].Subject))
	}
	if capGraph(nil) == nil {
		t.Fatal("nil graph should be stored as []")
	}
}

func TestLayoutGraphWipAndUnpushed(t *testing.T) {
	// origin has a; b and c are local. A copy has uncommitted work on b.
	g := layoutGraph([][]proto.GraphCommit{{gc("c", 30, "b"), gc("b", 20, "a"), gc("a", 10)}}, nil,
		[]wipNode{{Head: strings.Repeat("b", 8), At: 40, Text: "Uncommitted: 2 modified"},
			{Head: "notinthegraph", At: 50, Text: "skipped"}},
		[]string{strings.Repeat("a", 8)}, 100)
	if len(g.Rows) != 4 || !g.Rows[0].Wip || g.Rows[0].Subject != "Uncommitted: 2 modified" || !g.Wip {
		t.Fatalf("wip row: %+v", g.Rows)
	}
	if !g.Rows[1].Unpushed || !g.Rows[2].Unpushed || g.Rows[3].Unpushed || !g.Unpushed {
		t.Fatalf("unpushed: %+v", g.Rows)
	}
	var wipEdges int
	for _, e := range g.Edges {
		if e.Wip {
			wipEdges++
		}
	}
	if wipEdges != 1 {
		t.Fatalf("wip edges %d", wipEdges)
	}
	// Without known remote branches nothing is called unpushed.
	if g := layoutGraph([][]proto.GraphCommit{{gc("a", 10)}}, nil, nil, nil, 100); g.Unpushed {
		t.Fatal("unpushed without remotes")
	}
}

func TestGraphRowTagAndTip(t *testing.T) {
	r := GraphRow{Short: "abc1234", At: 1, Subject: "Fix it", Unpushed: true, Labels: []GraphLabel{
		{Text: "claude/some-really-long-branch · laptop", Class: "current", Title: "checked out on laptop"},
		{Text: "claude", Class: "agent", ActAt: 1}}}
	if tag := r.Tag(); tag.Text != "claude/some-rea…" {
		t.Fatalf("tag %q", tag.Text)
	}
	tip := r.Tip()
	for _, want := range []string{"abc1234", "Fix it", "checked out on laptop", "claude · idle", "On no remote yet"} {
		if !strings.Contains(tip, want) {
			t.Errorf("tip missing %q:\n%s", want, tip)
		}
	}
	w := GraphRow{Wip: true, Subject: "Uncommitted: 1 modified", ActAt: time.Now().Unix()}
	if tag := w.Tag(); tag.Class != "wip" || !working(tag.ActAt) || activity(tag.ActAt) != "working" {
		t.Fatalf("wip tag %+v", tag)
	}
	if working(time.Now().Unix()-activeFor-1) || working(0) {
		t.Fatal("stale activity counts as working")
	}
}

func TestGraphHorizontalMirrorsVertical(t *testing.T) {
	g := layoutGraph([][]proto.GraphCommit{{gc("c", 30, "b"), gc("b", 20, "a"), gc("a", 10)}}, nil, nil, nil, 100)
	// Newest on the right, oldest on the left, same lane on one row.
	if !(g.Rows[0].HX > g.Rows[1].HX && g.Rows[1].HX > g.Rows[2].HX) || g.Rows[0].HY != g.Rows[2].HY {
		t.Fatalf("horizontal points %+v", g.Rows)
	}
	if len(g.HEdges) != len(g.Edges) || g.HWidth < g.Rows[0].HX || g.HHeight <= graphHTop {
		t.Fatalf("horizontal %d edges, %dx%d", len(g.HEdges), g.HWidth, g.HHeight)
	}
}
