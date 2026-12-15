package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Workers bounds concurrent git processes.
var Workers = 4

// ScanReport summarizes one full scan.
type ScanReport struct {
	Results   []*Result
	Found     []Found
	Discovery Discovery
	Queued    int // items written to the outbox
	Errors    []error
}

// FullScan discovers every checkout, collects all of them, queues changed
// snapshots, refs and tombstones, and returns what it saw.
func FullScan(ctx context.Context, st *Store, c *Collector, enqueue bool) (*ScanReport, error) {
	roots, err := st.Roots()
	if err != nil {
		return nil, err
	}
	d := Discover(ctx, roots)
	rep := &ScanReport{Discovery: d, Found: d.Checkouts}

	// Mains first so linked worktrees can resolve their parent key.
	var mains, linked []Found
	for _, f := range d.Checkouts {
		if f.Kind == proto.KindLinkedWorktree {
			linked = append(linked, f)
		} else {
			mains = append(mains, f)
		}
	}
	for _, batch := range [][]Found{mains, linked} {
		results, errs := collectAll(ctx, c, batch)
		rep.Results = append(rep.Results, results...)
		rep.Errors = append(rep.Errors, errs...)
	}
	sort.SliceStable(rep.Results, func(i, j int) bool { return sortKey(rep.Results[i]) < sortKey(rep.Results[j]) })

	if !enqueue {
		return rep, nil
	}
	for _, r := range rep.Results {
		n, err := QueueResult(st, r)
		if err != nil {
			return rep, err
		}
		rep.Queued += n
	}
	n, err := queueVanished(st, d)
	rep.Queued += n
	return rep, err
}

func collectAll(ctx context.Context, c *Collector, fs []Found) ([]*Result, []error) {
	var (
		mu      sync.Mutex
		results []*Result
		errs    []error
		wg      sync.WaitGroup
		sem     = make(chan struct{}, Workers)
	)
	for _, f := range fs {
		wg.Add(1)
		sem <- struct{}{}
		go func(f Found) {
			defer wg.Done()
			defer func() { <-sem }()
			r, err := c.Collect(ctx, f)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			results = append(results, r)
		}(f)
	}
	wg.Wait()
	return results, errs
}

// QueueResult writes a changed snapshot (and changed refs) to the outbox.
func QueueResult(st *Store, r *Result) (int, error) {
	if r.Snapshot == nil {
		return 0, nil
	}
	n := 0
	if r.Changed {
		if err := st.Enqueue("checkout:"+r.Key, proto.IngestItem{
			Type: proto.ItemCheckout, StateHash: r.Hash, Snapshot: r.Snapshot,
		}); err != nil {
			return n, err
		}
		n++
	}
	if r.Refs != nil {
		b, _ := json.Marshal(struct {
			B []proto.Branch
			R []proto.RemoteInfo
			F int64
		}{r.Refs.Branches, r.Refs.Remotes, r.Refs.FetchedAt})
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		if st.Get("refs:"+r.Key) != h {
			if err := st.Enqueue("refs:"+r.Key, proto.IngestItem{Type: proto.ItemRepoRefs, RepoRefs: r.Refs}); err != nil {
				return n, err
			}
			_ = st.Set("refs:"+r.Key, h)
			n++
		}
	}
	return n, nil
}

// queueVanished tombstones checkouts the agent knew about but didn't find.
// Checkouts on an unplugged volume become "offline", not deleted.
func queueVanished(st *Store, d Discovery) (int, error) {
	found := map[string]bool{}
	for _, f := range d.Checkouts {
		found[f.Path] = true
	}
	rows, err := st.Checkouts()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, row := range rows {
		if found[row.Path] {
			continue
		}
		if _, err := os.Stat(row.Path); err == nil {
			continue // still on disk, just not reachable from a root right now
		}
		reason := proto.TombDeleted
		for _, r := range d.Offline {
			if under(row.Path, r.Path) || (r.VolumeUUID != "" && strings.HasPrefix(row.Locator, "vol:"+r.VolumeUUID+":")) {
				reason = proto.TombVolumeOffline
			}
		}
		if reason == proto.TombVolumeOffline && row.Status == "offline" {
			continue // already reported
		}
		if err := st.Enqueue("tomb:"+row.Key, proto.IngestItem{
			Type: proto.ItemTombstone, Tombstone: &proto.Tombstone{CheckoutKey: row.Key, Reason: reason},
		}); err != nil {
			return n, err
		}
		n++
		if reason == proto.TombVolumeOffline {
			// Clearing the hash forces a full snapshot when the volume returns.
			_ = st.SetStatus(row.Key, "offline")
			_ = st.ClearHash(row.Key)
		} else {
			_ = st.DeleteCheckout(row.Key)
		}
	}
	return n, nil
}

func under(p, dir string) bool {
	dir = strings.TrimSuffix(dir, string(filepath.Separator))
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

func sortKey(r *Result) string {
	if r.Snapshot == nil {
		return "\xff" + r.Key
	}
	return r.Snapshot.DisplayPath
}
