package agent

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

// What `stray uninstall` may delete from the state folder. Only files the agent
// itself makes are named: RT_HOME can point at a folder that holds other
// things, so the folder goes only when nothing else is left in it.

const (
	dbFile         = "agent.db"
	indexCopiesDir = "index-copies"
)

// HasData reports whether dir holds an agent database.
func HasData(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, dbFile))
	return err == nil
}

// RemoveTemp deletes what the daemon makes again on its next start.
func RemoveTemp(dir string) error {
	if err := os.RemoveAll(filepath.Join(dir, indexCopiesDir)); err != nil {
		return err
	}
	if err := remove(filepath.Join(dir, signalDir, configChanged)); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, signalDir)) // only when empty
	_ = os.Remove(dir)
	return nil
}

// RemoveData deletes the database: tracked folders, settings and this device's
// enrollment. No Store may have it open.
func RemoveData(dir string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := remove(filepath.Join(dir, dbFile+suffix)); err != nil {
			return err
		}
	}
	_ = os.Remove(dir)
	return nil
}

// MarkerFiles lists the agent tags (see detect.go) in the git dirs of every
// tracked checkout that can be reached now.
func MarkerFiles(ctx context.Context, st *Store) ([]string, error) {
	rows, err := st.Checkouts()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if _, err := os.Stat(r.Path); err != nil {
			continue
		}
		dirs, err := gitx.ResolveDirs(ctx, r.Path)
		if err != nil || seen[dirs.GitDir] {
			continue
		}
		seen[dirs.GitDir] = true
		if ReadMarker(dirs.GitDir) != nil {
			out = append(out, filepath.Join(dirs.GitDir, MarkerFile))
		}
	}
	return out, nil
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
