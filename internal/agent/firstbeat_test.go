package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Jacob-Rose/stray/internal/fixtures"
	"github.com/Jacob-Rose/stray/internal/proto"
)

// A starting daemon checks in (with its version) without waiting for the scan
// to be uploaded: here nothing else is answered until it has.
func TestDaemonChecksInFirst(t *testing.T) {
	e := setup(t, proto.PrivacyMeta)
	fixtures.Clean(t, e.root, "repo")
	beat := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proto.PathHeartbeat {
			once.Do(func() { close(beat) })
			_, _ = io.WriteString(w, "{}")
			return
		}
		select {
		case <-beat:
		case <-r.Context().Done():
		}
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	for k, v := range map[string]string{"server_url": srv.URL, "device_id": "d", "device_token": "t"} {
		if err := e.st.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	d := NewDaemon(e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.Coll = e.c
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-beat:
	case <-time.After(5 * time.Second):
		t.Fatal("no check-in while the upload was waiting")
	}
}
