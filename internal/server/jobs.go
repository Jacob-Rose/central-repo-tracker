package server

import (
	"sort"
	"sync"
	"time"
)

// jobStats records, in memory, when each background job last ran and how it
// went, for GET /api/v1/status.
type jobStats struct {
	mu   sync.Mutex
	jobs map[string]*JobStatus
}

type JobStatus struct {
	Name       string `json:"name"`
	LastStart  int64  `json:"last_start"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	NextDue    int64  `json:"next_due,omitempty"`
	Runs       int64  `json:"runs"`
	// Budget: compare calls used on the last run (compare job only).
	Budget *int `json:"budget_used,omitempty"`
}

// start returns a func that records the run's end; call it with the error
// (nil for success) and when the job is next due (0 = on demand).
func (j *jobStats) start(name string) func(err error, next time.Time) {
	t := time.Now()
	return func(err error, next time.Time) {
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.jobs == nil {
			j.jobs = map[string]*JobStatus{}
		}
		st := j.jobs[name]
		if st == nil {
			st = &JobStatus{Name: name}
			j.jobs[name] = st
		}
		st.LastStart = t.Unix()
		st.DurationMs = time.Since(t).Milliseconds()
		st.Error = ""
		if err != nil {
			st.Error = err.Error()
		}
		st.NextDue = 0
		if !next.IsZero() {
			st.NextDue = next.Unix()
		}
		st.Runs++
	}
}

func (j *jobStats) setBudget(name string, used int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if st := j.jobs[name]; st != nil {
		st.Budget = &used
	}
}

func (j *jobStats) list() []JobStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []JobStatus{}
	for _, st := range j.jobs {
		c := *st
		if st.Budget != nil {
			b := *st.Budget
			c.Budget = &b
		}
		out = append(out, c)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}
