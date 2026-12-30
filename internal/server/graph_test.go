package server

import (
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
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
	t.Parallel()
	// a ← b ← d (merge of b and c) on one device; a ← c on another, which
	// also has e on top of d. Joined by SHA.
	one := []proto.GraphCommit{gc("d", 40, "b", "c"), gc("b", 20, "a"), gc("c", 30, "a"), gc("a", 10)}
	two := []proto.GraphCommit{gc("e", 50, "d"), gc("d", 40, "b", "c"), gc("c", 30, "a")}
	two[2].Subject = "from two"
	g := layoutGraph([][]proto.GraphCommit{one, two}, map[string][]GraphLabel{strings.Repeat("e", 8): {{Text: "main"}}}, nil, nil, 100, graphOpts{})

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
	g = layoutGraph([][]proto.GraphCommit{{gc("b", 2, "a")}}, nil, nil, nil, 100, graphOpts{})
	if !g.Truncated || len(g.Edges) != 1 || !strings.HasSuffix(g.Edges[0].D, "L8 26") {
		t.Fatalf("truncated graph %+v", g)
	}
	if layoutGraph(nil, nil, nil, nil, 100, graphOpts{}) != nil {
		t.Fatal("no graphs should be no graph")
	}
}

func TestCapGraph(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	// origin has a; b and c are local. A copy has uncommitted work on b.
	g := layoutGraph([][]proto.GraphCommit{{gc("c", 30, "b"), gc("b", 20, "a"), gc("a", 10)}}, nil,
		[]wipNode{{Head: strings.Repeat("b", 8), At: 40, Text: "Uncommitted: 2 modified"},
			{Head: "notinthegraph", At: 50, Text: "skipped"}},
		[]string{strings.Repeat("a", 8)}, 100, graphOpts{})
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
	if g := layoutGraph([][]proto.GraphCommit{{gc("a", 10)}}, nil, nil, nil, 100, graphOpts{}); g.Unpushed {
		t.Fatal("unpushed without remotes")
	}
}

func TestGraphRowTagAndTip(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	g := layoutGraph([][]proto.GraphCommit{{gc("c", 30, "b"), gc("b", 20, "a"), gc("a", 10)}}, nil, nil, nil, 100, graphOpts{})
	// Newest on the right, oldest on the left, same lane on one row.
	if !(g.Rows[0].HX > g.Rows[1].HX && g.Rows[1].HX > g.Rows[2].HX) || g.Rows[0].HY != g.Rows[2].HY {
		t.Fatalf("horizontal points %+v", g.Rows)
	}
	if len(g.HEdges) != len(g.Edges) || g.HWidth < g.Rows[0].HX || g.HHeight <= graphHTop {
		t.Fatalf("horizontal %d edges, %dx%d", len(g.HEdges), g.HWidth, g.HHeight)
	}
}

// Squashed: straight runs fold into their newest commit; merges, splits and
// labeled commits stay.
func TestLayoutGraphSquash(t *testing.T) {
	t.Parallel()
	// h ─ g ─ f(merge) ─ e ─ d ─ b ─ a, with c2 ─ c1 branching off b into f.
	cs := []proto.GraphCommit{gc("h", 90, "g"), gc("g", 80, "f"), gc("f", 70, "e", "2"), gc("e", 60, "d"),
		gc("2", 55, "1"), gc("d", 50, "b"), gc("1", 45, "b"), gc("b", 20, "a"), gc("a", 10)}
	for i := range cs {
		cs[i].Subject = "did " + cs[i].OID[:1]
	}
	rows := func(g *Graph) string {
		var out []string
		for _, r := range g.Rows {
			s := r.OID[:1]
			for i, c := range r.Folded {
				if i > 0 {
					s += c.OID[:1]
				}
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	g := layoutGraph([][]proto.GraphCommit{cs}, nil, nil, nil, 100, graphOpts{Squash: true})
	if got := rows(g); got != "hg f ed 21 ba" {
		t.Fatalf("squashed rows %q", got)
	}
	// hg→f, f→ed, f→21, ed→ba, 21→ba.
	if len(g.Edges) != 5 || len(g.HEdges) != 5 || g.Truncated || !g.Squashed {
		t.Fatalf("edges %d, truncated %v", len(g.Edges), g.Truncated)
	}
	tip := g.Rows[0].Tip()
	for _, want := range []string{"2 commits", "did h", "did g"} {
		if !strings.Contains(tip, want) {
			t.Errorf("tip missing %q:\n%s", want, tip)
		}
	}
	if d := g.Rows[0].Desc(); d != "2× did h" {
		t.Errorf("desc %q", d)
	}

	// A ref, uncommitted work and the pushed boundary each end a run.
	line := []proto.GraphCommit{gc("f", 60, "e"), gc("e", 50, "d"), gc("d", 40, "c"), gc("c", 30, "b"), gc("b", 20, "a"), gc("a", 10)}
	g = layoutGraph([][]proto.GraphCommit{line}, map[string][]GraphLabel{strings.Repeat("e", 8): {{Text: "x"}}},
		[]wipNode{{Head: strings.Repeat("f", 8), At: 70, Text: "Uncommitted"}}, []string{strings.Repeat("c", 8)}, 100, graphOpts{Squash: true})
	if got := rows(g); got != "w f ed cba" {
		t.Fatalf("bounded runs %q", got)
	}
	// History cut off below still runs off the end.
	g = layoutGraph([][]proto.GraphCommit{line}, nil, nil, nil, 3, graphOpts{Squash: true})
	if rows(g) != "fed" || !g.More || !g.Truncated || len(g.Edges) != 1 {
		t.Fatalf("cut off: %q %+v", rows(g), g)
	}
}

func TestGraphRowText(t *testing.T) {
	t.Parallel()
	r := GraphRow{Short: "abc1234", At: 1}
	if r.Desc() != noDescription || !strings.Contains(r.Tip(), noDescription) {
		t.Fatalf("no subject: %q / %q", r.Desc(), r.Tip())
	}
	r.Subject = strings.Repeat("é", 50)
	if d := []rune(r.Desc()); len(d) != graphHDesc || d[len(d)-1] != '…' {
		t.Fatalf("long subject: %q", string(d))
	}
	r.Labels = []GraphLabel{{Text: "a"}, {Text: "b"}, {Text: "c"}, {Text: "d"}, {Text: "e"}}
	if len(r.ShownLabels()) != 3 || strings.Join(r.HiddenLabels(), "") != "de" {
		t.Fatalf("labels %v + %v", r.ShownLabels(), r.HiddenLabels())
	}
}

// A squash-merged branch joins the commit it landed as, and the default
// branch keeps the first lane.
func TestLayoutGraphLandedMerge(t *testing.T) {
	t.Parallel()
	r := func(s string) string { return strings.Repeat(s, 8) }
	// main: a ─ b ─ m ─ n. The branch 1 ─ 2 left a, was squashed as m, and
	// went on to 3. "9" left b and isn't merged.
	cs := []proto.GraphCommit{gc("9", 80, "b"), gc("3", 70, "2"), gc("n", 60, "m"), gc("m", 50, "b"), gc("2", 40, "1"),
		gc("1", 30, "a"), gc("b", 20, "a"), gc("a", 10)}
	o := graphOpts{Main: "main", MainTips: []string{r("m")}, MainLocal: []string{r("n"), r("a")}, Merges: []forge.Merge{
		{Number: 7, Head: "topic", HeadOID: r("2"), Landed: r("m")},
		{Number: 5, Head: "real", HeadOID: r("a"), Landed: r("b")}, // git knows
		{Number: 6, Head: "gone", HeadOID: "elsewhere", Landed: r("b")}}}
	labels := map[string][]GraphLabel{}
	g := layoutGraph([][]proto.GraphCommit{cs}, labels, nil, nil, 100, o)
	l := lanes(g)
	for _, c := range []string{"n", "m", "b", "a"} {
		if l[c] != 0 {
			t.Errorf("main's %s in lane %d", c, l[c])
		}
	}
	for _, c := range []string{"9", "3", "2", "1"} {
		if l[c] == 0 {
			t.Errorf("%s in main's lane", c)
		}
	}
	landed := 0
	for _, e := range g.Edges {
		if e.Landed {
			landed++
		}
	}
	if landed != 1 || !g.Landed || labels[r("2")][0].Text != "topic · merged #7" {
		t.Fatalf("%d landed edges, labels %v", landed, labels)
	}
	for _, row := range g.Rows {
		if row.OID == r("m") && (!row.Merge || !strings.Contains(row.Tip(), "Merges #7 from topic")) {
			t.Errorf("landing row %q", row.Tip())
		}
	}
	if len(cs[3].Parents) != 1 {
		t.Error("changed the commit it was given")
	}

	// Squashed, the landing commit and the branch's merged tip keep points.
	o.Squash = true
	g = layoutGraph([][]proto.GraphCommit{cs}, nil, nil, nil, 100, o)
	var got string
	for _, row := range g.Rows {
		got += row.OID[:1]
	}
	if got != "93nm2ba" {
		t.Fatalf("squashed %q", got)
	}
}
