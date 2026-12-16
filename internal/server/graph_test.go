package server

import (
	"strings"
	"testing"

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
	g := layoutGraph([][]proto.GraphCommit{one, two}, map[string][]GraphLabel{strings.Repeat("e", 8): {{Text: "main"}}}, nil, nil)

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
	g = layoutGraph([][]proto.GraphCommit{{gc("b", 2, "a")}}, nil, nil, nil)
	if !g.Truncated || len(g.Edges) != 1 || !strings.HasSuffix(g.Edges[0].D, "V26") {
		t.Fatalf("truncated graph %+v", g)
	}
	if layoutGraph(nil, nil, nil, nil) != nil {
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
		[]string{strings.Repeat("a", 8)})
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
	if g := layoutGraph([][]proto.GraphCommit{{gc("a", 10)}}, nil, nil, nil); g.Unpushed {
		t.Fatal("unpushed without remotes")
	}
}
