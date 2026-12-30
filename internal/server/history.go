package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A repo's history: what changed in its copies, grouped by day. The page has
// the newest days, one line each until opened; its script asks for older
// ones as it is scrolled (repoHistoryPart).

// historyDays is how many days with events load at a time.
const historyDays = 7

type Event struct {
	At         int64
	CheckoutID int64
	Device     string
	Name       string
	Summary    string
}

type History struct {
	Days   []*HistoryDay
	Before int64 // ask for the days before this for older ones (0: no more)
}

type HistoryDay struct {
	Start   int64 // midnight, unix
	Label   string
	Count   int // events
	Names   []string
	Entries []*HistoryEntry // newest first
	Open    bool
}

// HistoryEntry is one event, or a run of a copy's file counts going up and
// down in one day, as their sum.
type HistoryEntry struct {
	Event         // the newest one
	From    int64 // when the run's oldest event was
	Parts   []HistoryPart
	Steps   []Event // the run, newest first; nil for a single event
	changes []countChange
}

type HistoryPart struct {
	Text  string
	Minor bool // only file counts
}

type countChange struct{ name, from, to string }

// fileCounts reads an event that says only how many files are changed
// ("modified 1 → 2; untracked 0 → 1", see diffSummary).
func fileCounts(summary string) ([]countChange, bool) {
	var out []countChange
	for _, p := range strings.Split(summary, "; ") {
		c, ok := fileCount(p)
		if !ok {
			return nil, false
		}
		out = append(out, c)
	}
	return out, true
}

func fileCount(part string) (c countChange, ok bool) {
	f := strings.Fields(part)
	if len(f) != 4 || f[2] != "→" || !slices.Contains([]string{"modified", "staged", "untracked"}, f[0]) {
		return c, false
	}
	return countChange{f[0], f[1], f[3]}, true
}

// addOlder adds the event before the run's oldest one, a file count change
// like the rest.
func (e *HistoryEntry) addOlder(ev Event, cs []countChange) {
	if e.Steps == nil {
		e.Steps = []Event{e.Event}
	}
	e.Steps, e.From = append(e.Steps, ev), ev.At
	for _, c := range cs {
		i := slices.IndexFunc(e.changes, func(x countChange) bool { return x.name == c.name })
		if i < 0 {
			e.changes = append(e.changes, c)
		} else {
			e.changes[i].from = c.from
		}
	}
}

func (e *HistoryEntry) finish() {
	if e.Steps == nil {
		for _, p := range strings.Split(e.Summary, "; ") {
			_, minor := fileCount(p)
			e.Parts = append(e.Parts, HistoryPart{p, minor})
		}
		return
	}
	for _, c := range e.changes {
		if c.from != c.to {
			e.Parts = append(e.Parts, HistoryPart{fmt.Sprintf("%s %s → %s", c.name, c.from, c.to), true})
		}
	}
	if len(e.Parts) == 0 {
		e.Parts = []HistoryPart{{"files edited, same counts after", true}}
	}
}

func dayStart(unix int64) time.Time {
	y, m, d := time.Unix(unix, 0).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func dayLabel(day, now time.Time) string {
	today := dayStart(now.Unix())
	switch {
	case day.Equal(today):
		return "Today"
	case day.Equal(today.AddDate(0, 0, -1)):
		return "Yesterday"
	case day.Year() == today.Year():
		return day.Format("Mon 2 Jan")
	}
	return day.Format("Mon 2 Jan 2006")
}

// historyBuilder groups events, given newest first.
type historyBuilder struct {
	h    History
	max  int                     // days
	runs map[int64]*HistoryEntry // the day's newest entry per copy, if more can join it
}

// add takes the next older event; false: the history is full.
func (b *historyBuilder) add(ev Event) bool {
	start := dayStart(ev.At)
	var day *HistoryDay
	if n := len(b.h.Days); n > 0 {
		day = b.h.Days[n-1]
	}
	if day == nil || day.Start != start.Unix() {
		if len(b.h.Days) == b.max {
			b.h.Before = day.Start
			return false
		}
		day = &HistoryDay{Start: start.Unix(), Label: dayLabel(start, time.Now())}
		b.h.Days = append(b.h.Days, day)
		b.runs = map[int64]*HistoryEntry{}
	}
	day.Count++
	if !slices.Contains(day.Names, ev.Name) {
		day.Names = append(day.Names, ev.Name)
	}
	cs, minor := fileCounts(ev.Summary)
	if run := b.runs[ev.CheckoutID]; minor && run != nil {
		run.addOlder(ev, cs)
		return true
	}
	e := &HistoryEntry{Event: ev, From: ev.At, changes: cs}
	day.Entries = append(day.Entries, e)
	if minor {
		b.runs[ev.CheckoutID] = e
	} else {
		delete(b.runs, ev.CheckoutID)
	}
	return true
}

func (b *historyBuilder) done() *History {
	for _, d := range b.h.Days {
		for _, e := range d.Entries {
			e.finish()
		}
	}
	return &b.h
}

// repoHistory is the newest days of a repo's history before a time (0: now).
func (s *Server) repoHistory(ctx context.Context, repoID, before int64) (*History, error) {
	own, args := scope(ctx, ownDevice)
	args = append([]any{labelViewer(ctx), repoID, before, before}, args...)
	rows, err := s.DB.QueryContext(ctx, `SELECT e.at, c.id, `+deviceLabelSQL+`, c.name, e.summary FROM checkout_events e
		JOIN checkouts c ON c.id = e.checkout_id JOIN devices d ON d.id = c.device_id LEFT JOIN users u ON u.id = d.user_id
		WHERE c.repo_id = ? AND (? = 0 OR e.at < ?)`+own+` ORDER BY e.at DESC, e.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	b := historyBuilder{max: historyDays}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.At, &e.CheckoutID, &e.Device, &e.Name, &e.Summary); err != nil {
			return nil, err
		}
		if !b.add(e) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	h := b.done()
	if before == 0 && len(h.Days) > 0 {
		h.Days[0].Open = true
	}
	return h, nil
}

func historyBefore(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	return max(n, 0)
}

// repoHistoryPart is older days of the repo page's history alone, which the
// page adds as it's scrolled.
func (s *Server) repoHistoryPart(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	repo, err := s.repoByID(r.Context(), id)
	if err != nil || repo == nil {
		http.NotFound(w, r)
		return
	}
	h, err := s.repoHistory(r.Context(), id, historyBefore(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	var buf bytes.Buffer
	if err := s.pages.t["repo"].ExecuteTemplate(&buf, "history", repoData{Repo: repo, History: h}); err != nil {
		s.Log.Error("render", "page", "history", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}
