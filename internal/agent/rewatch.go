package agent

import (
	"context"
	"time"
)

// scanNear is the rescan for a change in which checkouts exist. Discovery is
// complete, as in a full scan: it's cheap, and it is what tells a deleted
// checkout from a moved or unplugged one. But only checkouts the change can
// have affected are watched anew and collected; the watches of the others are
// intact, so they have reported their own changes.
func (d *Daemon) scanNear(ctx context.Context, touched map[string]bool) error {
	start := time.Now()
	collected := 0
	rep, err := scanThen(ctx, d.St, d.collector(), true, func(rep *ScanReport) map[string]bool {
		only := d.rewatchNear(ctx, rep, touched)
		collected = len(only)
		return only
	})
	if err != nil {
		return err
	}
	d.kickFlush()
	d.reportDenied(rep.Discovery.Denied)
	d.Log.Info("rescanned what changed", "checkouts", len(rep.Found), "collected", collected, "queued", rep.Queued,
		"took", time.Since(start).Round(time.Millisecond))
	d.mu.Lock()
	short := d.watchesShort()
	d.mu.Unlock()
	if short {
		d.requestFull() // the budget just ran out: share it out by activity
	}
	return nil
}

// rewatchNear brings the watches in line with what was discovered, replacing
// only those of checkouts that are new, gone, different, or near a touched
// path. It returns the checkouts to collect.
func (d *Daemon) rewatchNear(ctx context.Context, rep *ScanReport, touched map[string]bool) map[string]bool {
	found := map[string]Found{}
	for _, f := range rep.Found {
		found[f.Path] = f
	}

	d.mu.Lock()
	redo, moved := map[string]bool{}, []string{} // moved: appeared or went away
	for p, f := range found {
		if w := d.byPath[p]; w == nil {
			redo[p] = true
			if !f.Missing { // those are never watched
				moved = append(moved, p)
			}
		} else if w.f != f {
			redo[p] = true
		}
	}
	for p := range d.byPath {
		if _, ok := found[p]; !ok {
			redo[p] = true
			moved = append(moved, p)
		}
		for t := range touched {
			if under(p, t) {
				redo[p] = true
			}
		}
	}
	// Worktrees watch their repository's shared git dir. If that may have been
	// replaced, so must all their watches on it.
	for p := range redo {
		w := d.byPath[p]
		if w == nil || w.dirs.GitDir != w.dirs.CommonDir {
			continue
		}
		for q, o := range d.byPath {
			if o.dirs.CommonDir == w.dirs.CommonDir {
				redo[q] = true
			}
		}
	}
	// What is nested in a checkout decides which of its folders are its own.
	for p := range d.byPath {
		for _, m := range moved {
			if m != p && under(m, p) {
				redo[p] = true
			}
		}
	}
	d.unwatch(redo)

	containers := map[string]bool{}
	for _, c := range rep.Discovery.Containers {
		containers[c] = true
	}
	for c := range d.containers {
		if !containers[c] {
			delete(d.containers, c)
			d.release(c)
		}
	}
	for dir := range d.offline {
		delete(d.offline, dir)
		d.release(dir)
	}
	collect := map[string]bool{}
	for p := range redo {
		collect[p] = true
	}
	for p, w := range d.byPath {
		if !w.treeOK { // no working-tree watches: any rescan is a chance to see edits
			collect[p] = true
		}
	}
	d.mu.Unlock()

	for _, f := range rep.Found {
		if !redo[f.Path] {
			continue
		}
		key := ""
		if row, err := d.St.CheckoutFor(Locator(f.Path, f.Root), f.Path); err == nil {
			key = row.Key
		}
		d.watchCheckout(ctx, f, key)
	}
	// Adding a watch that exists is a no-op, and renews one whose folder was
	// replaced.
	for _, c := range rep.Discovery.Containers {
		d.watchContainer(c, rootFor(c, rep))
	}
	for _, r := range append(rep.Discovery.Offline, rep.Discovery.Gone...) {
		d.watchForReturn(r.Path)
	}
	return collect
}

// unwatch drops these checkouts and every watch only they needed. Call with
// mu held.
func (d *Daemon) unwatch(paths map[string]bool) {
	for p := range paths {
		delete(d.byPath, p)
	}
	for k, p := range d.byKey {
		if paths[p] {
			delete(d.byKey, k)
		}
	}
	for dir, owners := range d.dirOwners {
		var keep []string
		for _, o := range owners {
			if !paths[o] {
				keep = append(keep, o)
			}
		}
		if len(keep) == len(owners) {
			continue
		}
		if len(keep) > 0 {
			d.dirOwners[dir] = keep
			continue
		}
		delete(d.dirOwners, dir)
		delete(d.gitDirs, dir)
		d.release(dir)
	}
}

// forgetTree drops the watches on a directory that was deleted or moved away,
// and on everything in it. Call with mu held.
func (d *Daemon) forgetTree(dir string) {
	for p := range d.dirOwners {
		if under(p, dir) {
			delete(d.dirOwners, p)
			delete(d.gitDirs, p)
			d.release(p)
		}
	}
}

// release removes the OS watch on dir unless something still needs it. Call
// with mu held, after removing dir from the map it was in.
func (d *Daemon) release(dir string) {
	_, container := d.containers[dir]
	if len(d.dirOwners[dir]) == 0 && !container && !d.offline[dir] && dir != d.signalDir {
		_ = d.w.Remove(dir)
	}
}

// treeWatches is how many working-tree directories are watched.
func (d *Daemon) treeWatches() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dirOwners) - len(d.gitDirs)
}

// watchesShort reports whether some checkout has no working-tree watches for
// lack of budget. Full rescans then decide who gets them, by activity. Call
// with mu held.
func (d *Daemon) watchesShort() bool {
	if !treeWatchSupported() {
		return false
	}
	for _, w := range d.byPath {
		if !w.treeOK {
			return true
		}
	}
	return false
}
