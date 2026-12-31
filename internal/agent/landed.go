package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Did a deleted worktree's unfinished work survive? Agents commit, merge and
// remove a worktree faster than its clean state is reported, or copy its files
// to another branch, so its last snapshot looks like lost work.
//
// Only content counts, never names or times: while a linked worktree is dirty,
// the agent keeps the git blob ID of each dirty file (worktree_work, in its own
// database; never sent). When the worktree is gone, its work landed if the
// default branch has those same files. That may happen later, so what isn't
// there yet is looked for again whenever the repo's refs change, for a week.
// Whenever it can't tell, the answer is no: a false alert beats a missed one.

const (
	// Worktrees with more dirty work than this aren't tracked, so losing one
	// always alerts.
	maxWorkFiles = 500
	maxWorkBytes = 50 << 20

	// lostFor is how long lost work is looked for: as long as the server alerts.
	lostFor = 7 * 24 * time.Hour
)

type workFile struct {
	Stamp string `json:"s,omitempty"` // size and mtime when hashed; "" = hash again next time
	Blob  string `json:"b"`
}

// lostWork is what recheckLost needs once the checkout's row is gone.
type lostWork struct {
	Head    string `json:"head"`
	Commits bool   `json:"commits,omitempty"` // Head has commits that weren't pushed
	Gone    bool   `json:"gone,omitempty"`    // Tombstone.Gone
}

// trackWork records what the dirty files of a linked worktree contain. Files
// that haven't changed since the last call aren't read again.
func (c *Collector) trackWork(ctx context.Context, dir, key string, entries []gitx.Entry) {
	var prev string
	_ = c.Store.db.QueryRow(`SELECT files FROM worktree_work WHERE checkout_key = ?`, key).Scan(&prev)
	files := c.workFiles(ctx, dir, entries, prev)
	if len(files) == 0 {
		if prev != "" {
			_, _ = c.Store.db.Exec(`DELETE FROM worktree_work WHERE checkout_key = ?`, key)
		}
		return
	}
	if b, err := json.Marshal(files); err == nil && string(b) != prev {
		_, _ = c.Store.db.Exec(`INSERT INTO worktree_work (checkout_key, files) VALUES (?, ?)
			ON CONFLICT(checkout_key) DO UPDATE SET files = excluded.files`, key, string(b))
	}
}

// workFiles is the content of every dirty file, or nil if there are none or
// any can't be vouched for.
func (c *Collector) workFiles(ctx context.Context, dir string, entries []gitx.Entry, prev string) map[string]workFile {
	old := map[string]workFile{}
	_ = json.Unmarshal([]byte(prev), &old)
	files := map[string]workFile{}
	var changed []string
	var size int64
	for _, e := range entries {
		switch {
		case e.Kind == gitx.EntryIgnored:
			continue
		case e.Conflicted():
			files[e.Path] = workFile{Blob: gitx.AnyChange}
			continue
		case e.Submodule, c.Privacy.Denied(e.Path),
			e.Staged() && e.Unstaged(): // two versions, and only one is on disk
			return nil
		}
		fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(e.Path)))
		if os.IsNotExist(err) && (e.XY == "D." || e.XY == ".D") {
			files[e.Path] = workFile{Blob: gitx.Deleted}
			continue
		}
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		if size += fi.Size(); size > maxWorkBytes || len(files) >= maxWorkFiles {
			return nil
		}
		f := workFile{Stamp: fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())}
		if o := old[e.Path]; o.Stamp == f.Stamp {
			f.Blob = o.Blob
		} else {
			changed = append(changed, e.Path)
			if time.Since(fi.ModTime()) < 3*time.Second {
				f.Stamp = "" // another write could leave the same mtime (exFAT: 2s steps)
			}
		}
		files[e.Path] = f
	}
	ids, err := gitx.HashFiles(ctx, dir, changed)
	if err != nil {
		return nil
	}
	for i, p := range changed {
		files[p] = workFile{Stamp: files[p].Stamp, Blob: ids[i]}
	}
	return files
}

// vanishedWorkLanded reports whether a vanished linked worktree's unfinished
// work has landed. If not, but it still could, recheckLost will look again.
func vanishedWorkLanded(ctx context.Context, st *Store, row CheckoutRow, parentKey, mainPath string, gone bool) bool {
	// Rows of checkouts forgotten some other way, and of work never found.
	_, _ = st.db.Exec(`DELETE FROM worktree_work WHERE lost_at < ?
		AND (lost_at > 0 OR checkout_key NOT IN (SELECT key FROM checkouts))`, time.Now().Add(-lostFor).Unix())

	var s proto.Snapshot
	if mainPath == "" || row.LastSnapshot == "" || json.Unmarshal([]byte(row.LastSnapshot), &s) != nil {
		return false
	}
	dirty := s.Counts.Dirty()
	if !dirty && (s.Upstream == nil || s.Upstream.Ahead == 0) {
		return false // nothing that could look lost
	}
	files := "{}"
	if dirty && st.db.QueryRow(`SELECT files FROM worktree_work WHERE checkout_key = ?`, row.Key).Scan(&files) != nil {
		return false // not tracked: can't tell, now or later
	}
	lost := lostWork{Head: s.Head.OID, Gone: gone,
		Commits: s.Upstream == nil || s.Upstream.Gone || s.Upstream.Ahead > 0}
	if lost.landed(ctx, mainPath, files) {
		_, _ = st.db.Exec(`DELETE FROM worktree_work WHERE checkout_key = ?`, row.Key)
		return true
	}
	b, _ := json.Marshal(lost)
	_, _ = st.db.Exec(`INSERT INTO worktree_work (checkout_key, files, lost, parent_key, lost_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(checkout_key) DO UPDATE SET lost = excluded.lost, parent_key = excluded.parent_key, lost_at = excluded.lost_at`,
		row.Key, files, string(b), parentKey, time.Now().Unix())
	return false
}

func (l lostWork) landed(ctx context.Context, mainPath, files string) bool {
	var fs map[string]workFile
	if l.Head == "" || json.Unmarshal([]byte(files), &fs) != nil {
		return false
	}
	blobs := make(map[string]string, len(fs))
	for p, f := range fs {
		blobs[p] = f.Blob
	}
	onto := gitx.LandingRefs(ctx, mainPath)
	return (!l.Commits || gitx.LandedCommits(ctx, mainPath, l.Head, onto)) &&
		gitx.LandedFiles(ctx, mainPath, l.Head, onto, blobs)
}

// recheckLost looks again for the lost work of a main checkout's worktrees,
// after its refs changed, and tells the server about any that has landed. It
// returns how many items it queued.
func recheckLost(ctx context.Context, st *Store, mainKey string) int {
	type item struct{ key, files, lost string }
	rows, err := st.db.Query(`SELECT checkout_key, files, lost FROM worktree_work WHERE parent_key = ? AND lost_at > ?`,
		mainKey, time.Now().Add(-lostFor).Unix())
	if err != nil {
		return 0
	}
	var items []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.key, &it.files, &it.lost) == nil {
			items = append(items, it)
		}
	}
	rows.Close()
	if len(items) == 0 {
		return 0
	}
	main, err := st.Checkout(mainKey)
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range items {
		var l lostWork
		if json.Unmarshal([]byte(it.lost), &l) != nil || !l.landed(ctx, main.Path, it.files) {
			continue
		}
		if st.Enqueue("tomb:"+it.key, proto.IngestItem{Type: proto.ItemTombstone, Tombstone: &proto.Tombstone{
			CheckoutKey: it.key, Reason: proto.TombDeleted, Landed: true, Gone: l.Gone}}) == nil {
			_, _ = st.db.Exec(`DELETE FROM worktree_work WHERE checkout_key = ?`, it.key)
			n++
		}
	}
	return n
}
