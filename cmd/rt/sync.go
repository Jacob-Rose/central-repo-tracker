package main

import (
	"context"
	"fmt"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
)

func cmdEnroll(ctx context.Context, st *agent.Store, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: stray enroll <server-url> <code>   (get a code from the server's Devices page)")
	}
	resp, err := agent.Enroll(ctx, st, args[0], args[1])
	if err != nil {
		return err
	}
	fmt.Printf("Enrolled as device %s.\nNext: stray add (in a folder of repos), then stray sync (or stray service install).\n", resp.DeviceID)
	return nil
}

func cmdSync(ctx context.Context, st *agent.Store) error {
	c, err := agent.ClientFromStore(st)
	if err != nil {
		return err
	}
	rep, err := scanNow(ctx, st, true)
	if err != nil {
		return err
	}
	// Upload first, then reconcile (so the server isn't asked about states it
	// is about to receive), then upload anything reconcile re-queued.
	sent, err := c.Flush(ctx, st)
	if err != nil {
		return fmt.Errorf("upload: %w (%d sent, the rest stay queued)", err, sent)
	}
	re, err := c.Reconcile(ctx, st)
	if err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}
	if re > 0 {
		// Collect what the server asked for: refs, and copies on a shared drive.
		if _, err := scanNow(ctx, st, true); err != nil {
			return err
		}
	}
	n, err := c.Flush(ctx, st)
	sent += n
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if _, err := c.Heartbeat(ctx, st, nil); err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	fmt.Printf("%d checkouts scanned, %d changes queued, %d re-sent on server request, %d uploaded.\n",
		len(rep.Results), rep.Queued, re, sent)
	return nil
}
