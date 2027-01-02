package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/localui"
)

// stray ui [--port N] [--no-open]: this machine's repos in the browser.
func cmdUI(ctx context.Context, st *agent.Store, args []string) error {
	port, open := 7420, true
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--no-open":
			open = false
		case "--port":
			if i+1 < len(args) {
				p, err := strconv.Atoi(args[i+1])
				if err != nil {
					return fmt.Errorf("bad port %q", args[i+1])
				}
				port = p
				i++
			}
		default:
			return fmt.Errorf("usage: stray ui [--port N] [--no-open]")
		}
	}
	ui, err := localui.New(st)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		// Taken (another stray ui?): any free port will do.
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
	}
	addr := ln.Addr().String()
	url := "http://" + addr + "/?t=" + ui.Token
	srv := &http.Server{Handler: ui.Handler(addr), ReadHeaderTimeout: 10 * time.Second}
	fmt.Printf("rt ui running at %s\n(Ctrl-C to stop)\n", url)
	if open {
		_ = localui.Open(url)
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
