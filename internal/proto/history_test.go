package proto

import (
	"encoding/json"
	"fmt"
	"testing"
)

// commits returns n "time subject" lines for commits from..from+n-1 of a
// history called name, newest first.
func commits(name string, from, n int) []string {
	var out []string
	for i := from + n - 1; i >= from; i-- {
		out = append(out, fmt.Sprintf("%d %s commit %d", 1_600_000_000+i, name, i))
	}
	return out
}

func TestHistoryOutOfDateCopyMatches(t *testing.T) {
	// Over many histories, so the sampling's luck averages out.
	for _, behind := range []int{0, 1, 7, 50, 400, 3000, 9900} {
		t.Run(fmt.Sprint(behind), func(t *testing.T) {
			t.Parallel()
			miss := 0
			for s := range 40 {
				full := commits(fmt.Sprint("p", s), 0, 12000)
				fresh, stale := SummarizeHistory(full), SummarizeHistory(full[behind:])
				if !stale.SameProject(fresh) || !fresh.SameProject(stale) || behind < 50 && !fresh.Candidate(stale) {
					miss++
				}
			}
			if miss > 1 {
				t.Errorf("copies %d commits behind: %d/40 not matched", behind, miss)
			}
		})
	}
	// The stale copy also has a few unpushed commits of its own.
	full := commits("q", 0, 600)
	stale := SummarizeHistory(append(commits("local", 1000, 3), full[200:]...))
	if !stale.SameProject(SummarizeHistory(full)) {
		t.Error("stale copy with local commits not matched")
	}
	young := commits("y", 0, 6)
	if !SummarizeHistory(young[2:]).SameProject(SummarizeHistory(young)) {
		t.Error("six-commit project not matched")
	}
	if SummarizeHistory(young[:3]).SameProject(SummarizeHistory(young[:3])) {
		t.Error("three-commit histories are too short to match on")
	}
}

func TestHistoryTemplateSiblingsStayApart(t *testing.T) {
	joined := 0
	for s := range 100 {
		base := commits(fmt.Sprint("starter", s), 0, 300)
		for _, own := range []int{historyNewest, 40, 500} {
			a := SummarizeHistory(append(commits(fmt.Sprint("a", s), 300, own), base...))
			b := SummarizeHistory(append(commits(fmt.Sprint("b", s), 300, own), base...))
			if a.SameProject(b) {
				joined++
			}
		}
	}
	if joined > 0 {
		t.Errorf("template siblings joined %d/300 times", joined)
	}
	if SummarizeHistory(commits("x", 0, 500)).SameProject(SummarizeHistory(commits("z", 0, 500))) {
		t.Error("unrelated histories matched")
	}
}

func TestHistoryRoundTrip(t *testing.T) {
	h := SummarizeHistory(commits("r", 0, 100))
	snap := Snapshot{RepoHints: RepoHints{History: h}}
	b, _ := json.Marshal(snap)
	var back Snapshot
	if err := json.Unmarshal(b, &back); err != nil || !back.RepoHints.History.SameProject(h) {
		t.Fatalf("history lost in JSON: %v", err)
	}
}
