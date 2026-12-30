package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}

func shortly(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestLifecycleCancelsAndWaits(t *testing.T) {
	t.Parallel()
	var l lifecycle
	type key struct{}
	reqCtx, endRequest := context.WithCancel(context.WithValue(context.Background(), key{}, "me"))
	started, stopped, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	l.run(reqCtx, "job", 0, func(ctx context.Context) {
		if ctx.Value(key{}) != "me" {
			t.Error("the request's values are gone")
		}
		endRequest()
		if ctx.Err() != nil {
			t.Error("the job ended with its request")
		}
		close(started)
		<-ctx.Done()
		close(stopped)
		<-finish // still cleaning up
	})
	waitFor(t, "job start", started)
	l.shutdown()
	l.shutdown() // harmless
	waitFor(t, "job hears the shutdown", stopped)
	if err := l.wait(shortly(t, 20*time.Millisecond)); err == nil || !strings.Contains(err.Error(), "job") {
		t.Fatalf("a job still running isn't named: %v", err)
	}
	close(finish)
	if err := l.wait(shortly(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleLateJobs(t *testing.T) {
	t.Parallel()
	var l lifecycle
	l.shutdown()
	if l.run(context.Background(), "again later", 0, func(context.Context) { t.Error("ran") }) {
		t.Error("repeatable job started while stopping")
	}
	ran := false
	if !l.run(context.Background(), "once", time.Minute, func(ctx context.Context) { ran = ctx.Err() == nil }) {
		t.Error("job with a grace refused while stopping")
	}
	if err := l.wait(shortly(t, 5*time.Second)); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if l.run(context.Background(), "once", time.Minute, func(context.Context) { t.Error("ran") }) {
		t.Error("job started after wait: the database may be closed")
	}
}

func TestLifecycleGraceEnds(t *testing.T) {
	t.Parallel()
	var l lifecycle
	l.run(context.Background(), "slow", 30*time.Millisecond, func(ctx context.Context) { <-ctx.Done() })
	began := time.Now()
	l.shutdown()
	if err := l.wait(shortly(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(began); d < 30*time.Millisecond {
		t.Errorf("cancelled after %v, before its grace", d)
	}
}

// A stop ends an agent's long poll like a timeout. Every connected agent
// holds one open, so each stop used to run into its time limit.
func TestStopEndsAgentPoll(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if _, err := h.srv.DB.Exec(`INSERT INTO devices (id, name, token_hash, created_at) VALUES ('d', 'd', ?, 1)`, hashToken("tok")); err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("GET", h.http.URL+"/v1/agent/events?wait=60", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	for i := 0; ; i++ {
		h.srv.Hub.mu.Lock()
		n := len(h.srv.Hub.waiters["d"])
		h.srv.Hub.mu.Unlock()
		if n == 1 {
			break
		}
		if i == 500 {
			t.Fatal("the poll never started waiting")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.srv.Stop()
	select {
	case got := <-status:
		if got != http.StatusNoContent {
			t.Fatalf("status %d, want 204", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll still open after Stop")
	}
}

// A sync stuck on a slow forge is cut short by a stop, and still due.
func TestStopInterruptsForgeSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	asked := make(chan struct{}, 10)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	id := h.addForge(t, "github", slow.URL, "tok")
	h.srv.startSync(context.Background(), id)
	h.srv.startSync(context.Background(), id) // waits for the first
	waitFor(t, "the forge is asked", asked)
	h.srv.Stop()
	if err := h.srv.Wait(shortly(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	var last int64
	var msg string
	if err := h.srv.DB.QueryRow(`SELECT last_sync, last_error FROM forge_accounts WHERE id = ?`, id).Scan(&last, &msg); err != nil || last != 0 || msg != "" {
		t.Errorf("last_sync %d, last_error %q, err %v: an interrupted sync counts as done", last, msg, err)
	}
}

// A notification is sent once, so one under way when the server stops is
// allowed to finish.
func TestStopLetsNotificationFinish(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	asked, answer := make(chan struct{}), make(chan struct{})
	got := make(chan string, 1)
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		<-answer
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	t.Cleanup(ntfy.Close)
	h.srv.push(context.Background(), ntfy.URL, "info", "/attention", []Item{{Severity: "warn", Title: "x", Detail: "hello"}})
	waitFor(t, "the push is sent", asked)
	h.srv.Stop()
	close(answer)
	if err := h.srv.Wait(shortly(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		if b != "hello" {
			t.Errorf("body %q", b)
		}
	default:
		t.Error("notification lost")
	}
	if e := h.srv.jobs.jobs["attention_notify"].Error; e != "" {
		t.Errorf("push failed: %s", e)
	}
}
