package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

// slowStatus is how long a git status takes before it's worth keeping a copy
// of the index for the next one.
const slowStatus = 150 * time.Millisecond

// indexCopies makes repeated status runs cheap in a checkout whose index is
// out of date, typically a fresh clone or worktree. There git can't tell from
// timestamps that files are unchanged and reads every one, each time, until
// something writes the index back. The user's next git status does; the agent
// must not, as its lock on the index could make their git command fail. So it
// refreshes a copy of its own, for as long as the real index stays the same.
type indexCopies struct {
	dir  string
	slow time.Duration

	mu     sync.Mutex
	n      int
	byPath map[string]indexCopy // worktree path → its copy
}

type indexCopy struct {
	file string
	of   os.FileInfo // the real index when it was copied
}

// newIndexCopies keeps copies in dir, which it empties: they're only known to
// the process that made them.
func newIndexCopies(dir string) *indexCopies {
	_ = os.RemoveAll(dir)
	return &indexCopies{dir: dir, slow: slowStatus, byPath: map[string]indexCopy{}}
}

// status is gitx.GetStatus for a worktree, through a copy when there is one.
func (x *indexCopies) status(ctx context.Context, path, gitDir string) (*gitx.Status, error) {
	if x == nil {
		return gitx.GetStatus(ctx, path)
	}
	index := filepath.Join(gitDir, "index")
	before, statErr := os.Stat(index)
	x.mu.Lock()
	c, ok := x.byPath[path]
	x.mu.Unlock()
	if ok {
		if statErr == nil && sameIndex(c.of, before) {
			if st, err := gitx.GetStatusVia(ctx, path, c.file); err == nil {
				return st, nil
			}
		}
		x.drop(path)
	}

	start := time.Now()
	st, err := gitx.GetStatus(ctx, path)
	if err == nil && statErr == nil && time.Since(start) >= x.slow {
		x.add(path, index, before)
	}
	return st, err
}

// sameIndex reports that the index wasn't written in between. Git replaces
// the file each time, so even a write within the clock's resolution shows.
func sameIndex(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// add copies the index for the next status. Failing to only costs time.
func (x *indexCopies) add(path, index string, of os.FileInfo) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for p := range x.byPath { // worktrees come and go
		if _, err := os.Stat(p); err != nil {
			x.dropLocked(p)
		}
	}
	if os.MkdirAll(x.dir, 0o700) != nil {
		return
	}
	x.dropLocked(path)
	x.n++
	file := filepath.Join(x.dir, strconv.Itoa(x.n))
	if err := copyIndex(index, file, of.ModTime()); err != nil {
		_ = os.Remove(file)
		return
	}
	if now, err := os.Stat(index); err != nil || !sameIndex(of, now) {
		_ = os.Remove(file) // written meanwhile
		return
	}
	x.byPath[path] = indexCopy{file: file, of: of}
}

// copyIndex copies the index with its modification time. Git compares files
// to that time to know which it can't trust the index about (changed right
// after it was written); a newer one would hide such changes.
func copyIndex(from, to string, mod time.Time) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(to, mod, mod)
}

func (x *indexCopies) drop(path string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dropLocked(path)
}

func (x *indexCopies) dropLocked(path string) {
	if c, ok := x.byPath[path]; ok {
		_ = os.Remove(c.file)
		delete(x.byPath, path)
	}
}
