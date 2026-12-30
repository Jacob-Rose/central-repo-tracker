package agent

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) count(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(s.b.String(), sub)
}

// A monotonic reading in the times compared would hide the sleep: that clock
// stops while the machine is suspended. == sees the reading, Equal doesn't.
func TestWallHasNoMonotonicReading(t *testing.T) {
	if w := (&Daemon{}).wall(); w != w.Round(0) {
		t.Errorf("wall() carries a monotonic reading: %v", w)
	}
}

func TestDaemonRescansAfterSleep(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "watched")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not now", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	for k, v := range map[string]string{"server_url": srv.URL, "device_id": "d", "device_token": "t"} {
		if err := e.st.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}

	var log syncBuffer
	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(&log, nil)))
	d.Coll = e.c
	d.BackstopEvery, d.HeartbeatEvery = 0, 200*time.Millisecond
	var slept atomic.Int64
	d.now = func() time.Time { return time.Now().Add(time.Duration(slept.Load())) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "initial scan", func() bool { return log.count("scan complete") == 1 })
	slept.Store(int64(8 * time.Hour))
	waitFor(t, "rescan after sleep", func() bool { return log.count("scan complete") == 2 })
	if n := log.count("resumed from sleep"); n != 1 {
		t.Errorf("noticed %d sleeps, want 1", n)
	}
}
