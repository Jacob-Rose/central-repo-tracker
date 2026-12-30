package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func TestHistoryFoldsFileCounts(t *testing.T) {
	t.Parallel()
	noon := dayStart(time.Now().Unix()).AddDate(0, 0, -3).Add(12 * time.Hour).Unix()
	b := historyBuilder{max: 2}
	for i, e := range []Event{ // newest first
		{CheckoutID: 1, Name: "a", Summary: "modified 2 → 5; untracked 0 → 1"},
		{CheckoutID: 2, Name: "b", Summary: "modified 0 → 1"}, // another copy's doesn't end a's run
		{CheckoutID: 1, Name: "a", Summary: "modified 0 → 2"},
		{CheckoutID: 1, Name: "a", Summary: "HEAD → abc; modified 4 → 0"},
		{CheckoutID: 1, Name: "a", Summary: "modified 3 → 4"},
	} {
		e.At = noon - int64(i)*60
		if !b.add(e) {
			t.Fatal("full after one day")
		}
	}
	old := noon - 5*86400
	if !b.add(Event{At: old, CheckoutID: 1, Name: "a", Summary: "modified 1 → 3"}) || b.add(Event{At: old - 86400, Summary: "x"}) {
		t.Fatal("want exactly two days")
	}
	h := b.done()
	if len(h.Days) != 2 || h.Before != dayStart(old).Unix() || h.Days[0].Count != 5 {
		t.Fatalf("%+v", h)
	}
	var got []string
	for _, e := range h.Days[0].Entries {
		s := e.Name + ":"
		for _, p := range e.Parts {
			s += fmt.Sprintf(" [%s %v]", p.Text, p.Minor)
		}
		got = append(got, fmt.Sprintf("%s %d", s, len(e.Steps)))
	}
	want := []string{
		"a: [modified 0 → 5 true] [untracked 0 → 1 true] 2",
		"b: [modified 0 → 1 true] 0",
		"a: [HEAD → abc false] [modified 4 → 0 true] 0",
		"a: [modified 3 → 4 true] 0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The repo page has the newest days; the rest come a few at a time, each once.
func TestHistoryPages(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("laptop", proto.PrivacyMeta)
	fixtures.Clean(t, d.root, "proj")
	d.sync(t)
	h.srv.DB.Exec(`DELETE FROM checkout_events`)
	noon := dayStart(time.Now().Unix()).Add(12 * time.Hour)
	const days = 2*historyDays + 3
	for i := range days {
		h.srv.DB.Exec(`INSERT INTO checkout_events (checkout_id, at, summary) SELECT id, ?, ? FROM checkouts`,
			noon.AddDate(0, 0, -i).Unix(), fmt.Sprintf("branch b%d → main", i))
	}
	web := h.login()
	page := h.get(web, "/repos/proj")
	if n := strings.Count(page, `class="day"`); n != historyDays || strings.Count(page, `class="day" data-key="day-`+itoa(dayStart(noon.Unix()).Unix())) != 1 {
		t.Fatalf("%d days on the page", n)
	}
	all := page
	for n := 0; ; n++ {
		_, rest, more := strings.Cut(page, `data-history-more="`)
		if !more {
			break
		}
		if n > 5 {
			t.Fatal("history never ends")
		}
		next, _, _ := strings.Cut(rest, `"`)
		if page = h.get(web, next); strings.Contains(page, "<html") || strings.Contains(page, " open>") {
			t.Fatalf("%s isn't closed days alone", next)
		}
		all += page
	}
	for i := range days {
		if n := strings.Count(all, fmt.Sprintf("branch b%d →", i)); n != 1 {
			t.Errorf("day %d shown %d times", i, n)
		}
	}
}
