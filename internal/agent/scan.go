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

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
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
	return scanThen(ctx, st, c, enqueue, nil)
}

// scanThen is FullScan, calling discovered (if set) once the checkouts
// are found and before any is collected. The daemon sets up its watches
// there, so a change is either in the snapshot or raises an event: none can
// land between a checkout's collect and its watch. discovered returns the
// paths to collect; nil collects every checkout.
func scanThen(ctx context.Context, st *Store, c *Collector, enqueue bool, discovered func(*ScanReport) map[string]bool) (*ScanReport, error) {
	roots, err := st.Roots()
	if err != nil {
		return nil, err
	}
	d := Discover(ctx, roots, st.Owners())

	rep := &ScanReport{Discovery: d, Found: d.Checkouts}
	var only map[string]bool
	if discovered != nil {
		only = discovered(rep)
	}

	// Mains first so linked worktrees can resolve their parent key.
	var mains, linked []Found
	for _, f := range d.Checkouts {
		if only != nil && !only[f.Path] {
			continue
		}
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
	n, err := queueVanished(ctx, st, d)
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
	if r.Withdraw {
		if err := st.Enqueue("tomb:"+r.Key, proto.IngestItem{
			Type: proto.ItemTombstone, Tombstone: &proto.Tombstone{CheckoutKey: r.Key, Reason: proto.TombDeleted},
		}); err != nil {
			return 0, err
		}
		_ = st.ClearHash(r.Key)
		_ = st.Unset("refs:" + r.Key)
		return 1, nil
	}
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
			G []proto.GraphCommit
		}{r.Refs.Branches, r.Refs.Remotes, r.Refs.FetchedAt, r.Refs.Graph})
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
func queueVanished(ctx context.Context, st *Store, d Discovery) (int, error) {
	found := map[string]bool{}
	for _, f := range d.Checkouts {
		found[f.Path] = true
	}
	rows, err := st.Checkouts()
	if err != nil {
		return 0, err
	}
	roots, err := st.Roots()
	if err != nil {
		return 0, err
	}
	overrides, err := st.Overrides()
	if err != nil {
		return 0, err
	}
	pathOf := map[string]string{}
	for _, row := range rows {
		pathOf[row.Key] = row.Path
	}
	// Unreadable isn't gone: a folder this process may not read (macOS
	// privacy protection, permissions) keeps its checkouts as they were, for
	// as long as the user tracks it.
	denied := map[string]bool{}
	// Parents that are here, unreadable, or away on a drive: their worktrees stay.
	keep := map[string]bool{}
	for _, row := range rows {
		if !found[row.Path] {
			_, err := os.Stat(row.Path)
			denied[row.Key] = IsDenied(err) || deniedUnder(row.Path, d.Denied)
		}
		if row.Status == "offline" || found[row.Path] ||
			denied[row.Key] && tracked(row.Path, pathOf[parentOf(row)], roots, overrides) {
			keep[row.Key] = true
		}
	}
	n := 0
	for _, row := range rows {
		if found[row.Path] {
			continue
		}
		if denied[row.Key] && keep[row.Key] {
			continue
		}
		reason := proto.TombDeleted
		for _, r := range d.Offline {
			if under(row.Path, r.Path) || (r.VolumeUUID != "" && strings.HasPrefix(row.Locator, "vol:"+r.VolumeUUID+":")) {
				reason = proto.TombVolumeOffline
			}
		}
		if _, err := os.Stat(row.Path); err == nil && !denied[row.Key] {
			// Still on disk, but not found. Withdrawn only when nothing
			// reaches it any more: no root covers it (removed, or turned
			// off), and for a linked worktree, its main is gone too.
			// Otherwise the walk or `git worktree list` just missed it.
			if parent := parentOf(row); parent != "" {
				if keep[parent] {
					continue
				}
			} else if coveredByRoot(row.Path, roots) {
				continue
			}
			reason = proto.TombDeleted
		}
		if reason == proto.TombVolumeOffline && row.Status == "offline" {
			continue // already reported
		}
		tomb := &proto.Tombstone{CheckoutKey: row.Key, Reason: reason}
		if reason == proto.TombDeleted {
			tomb.Landed = workLanded(ctx, row, pathOf[parentOf(row)])
			tomb.Gone = goneFromDrive(row)
		}
		if err := st.Enqueue("tomb:"+row.Key, proto.IngestItem{
			Type: proto.ItemTombstone, Tombstone: tomb,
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
			_ = st.Unset("refs:" + row.Key)
		}
	}
	return n, nil
}

// workLanded reports whether a vanished linked worktree's unfinished work, as
// of its last snapshot, has since landed on its repo's default branch: e.g. an
// agent committed, merged and removed the worktree faster than the snapshot of
// the clean state went out. mainPath is its main checkout.
func workLanded(ctx context.Context, row CheckoutRow, mainPath string) bool {
	if mainPath == "" || row.LastSnapshot == "" {
		return false
	}
	if _, err := os.Stat(mainPath); err != nil {
		return false
	}
	var s proto.Snapshot
	if json.Unmarshal([]byte(row.LastSnapshot), &s) != nil {
		return false
	}
	dirty := s.Counts.Dirty()
	if !dirty && (s.Upstream == nil || s.Upstream.Ahead == 0) {
		return false // nothing that could look lost
	}
	branch := s.Head.Branch
	if branch == "" {
		branch = s.OpBranch
	}
	onto := gitx.LandingRefs(ctx, mainPath)
	return gitx.Landed(ctx, mainPath, branch, s.Head.OID, dirty, s.ObservedAt, onto)
}

func deniedUnder(p string, denied []string) bool {
	for _, dir := range denied {
		if under(p, dir) {
			return true
		}
	}
	return false
}

// tracked reports whether the user still tracks a checkout that can't be read:
// a root covers it (or its main checkout, for a linked worktree) and privacy
// isn't off for it.
func tracked(p, mainPath string, roots []Root, overrides map[string]proto.PrivacyLevel) bool {
	for _, r := range roots {
		if r.Privacy != proto.PrivacyOff && (under(p, r.Path) || mainPath != "" && under(mainPath, r.Path)) {
			return LevelFor(p, r, overrides) != proto.PrivacyOff
		}
	}
	return false
}

func coveredByRoot(p string, roots []Root) bool {
	for _, r := range roots {
		if r.Privacy != proto.PrivacyOff && under(p, r.Path) {
			return true
		}
	}
	return false
}

// parentOf is the main checkout's key for a linked worktree, from the last
// snapshot sent.
func parentOf(row CheckoutRow) string {
	if row.LastSnapshot == "" {
		return ""
	}
	var s struct {
		ParentKey string `json:"parent_key"`
	}
	_ = json.Unmarshal([]byte(row.LastSnapshot), &s)
	return s.ParentKey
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
