package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// lifecycle is the server's one shutdown event, and the list of jobs that
// must hear it. Everything that outlives a request is started with run, and
// everything that waits inside a request (event streams, long polls) uses
// bind, so there is no separate signal to remember.
//
// Shutting down has two halves: stop tells everyone, wait returns once every
// job has ended, when it's safe to close the database. The zero value is ready.
type lifecycle struct {
	once sync.Once
	ctx  context.Context // ends when the server starts to stop
	stop context.CancelFunc

	mu      sync.Mutex
	running map[*string]struct{} // names of running jobs
	closed  bool                 // wait saw no jobs left: nothing may start
	idle    chan struct{}        // set by wait: closed when the last job ends
}

func (l *lifecycle) init() {
	l.once.Do(func() {
		l.ctx, l.stop = context.WithCancel(context.Background())
		l.running = map[*string]struct{}{}
	})
}

// shutdown sends the event. It doesn't wait, and may be called repeatedly.
func (l *lifecycle) shutdown() {
	l.init()
	l.stop()
}

// bind returns ctx, also cancelled once the server has been stopping for
// grace. Call the returned func when done with it.
func (l *lifecycle) bind(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	l.init()
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(l.ctx, func() {
		if grace <= 0 {
			cancel()
			return
		}
		time.AfterFunc(grace, cancel)
	})
	return ctx, func() { unhook(); cancel() }
}

// run starts fn in the background. fn's context keeps ctx's values (who is
// asking) but not its cancellation, so a job started by a request outlives
// it; it is cancelled once the server has been stopping for grace.
//
// grace 0 is for work that is simply done again later. Such a job no longer
// starts once the server is stopping. Give a grace to work that would be
// lost; it may start until the last job has ended. run reports whether fn
// was started.
func (l *lifecycle) run(ctx context.Context, name string, grace time.Duration, fn func(context.Context)) bool {
	l.init()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || grace <= 0 && l.ctx.Err() != nil {
		return false
	}
	key := &name
	l.running[key] = struct{}{}
	ctx, cancel := l.bind(context.WithoutCancel(ctx), grace)
	go func() {
		defer l.ended(key)
		defer cancel()
		fn(ctx)
	}()
	return true
}

func (l *lifecycle) ended(key *string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.running, key)
	if len(l.running) == 0 && l.idle != nil {
		l.closed = true
		close(l.idle)
		l.idle = nil
	}
}

// wait blocks until every job has ended, after which none can start. If ctx
// ends first, the error names the jobs still running. Call it once, after
// shutdown.
func (l *lifecycle) wait(ctx context.Context) error {
	l.init()
	l.mu.Lock()
	if len(l.running) == 0 {
		l.closed = true
		l.mu.Unlock()
		return nil
	}
	idle := make(chan struct{})
	l.idle = idle
	l.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for n := range l.running {
		names = append(names, *n)
	}
	if len(names) == 0 {
		return nil // the last one ended just now
	}
	slices.Sort(names)
	return fmt.Errorf("jobs still running: %s", strings.Join(names, ", "))
}
