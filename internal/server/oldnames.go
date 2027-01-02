package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The server used to be called rtd, and named its files after that.

const (
	dbFile       = "stray.db"
	backupPrefix = "stray-"

	oldDBFile          = "rtd.db"
	oldBackupPrefix    = "rtd-"
	oldReadTokenPrefix = "rtr_"
)

// adoptOldFiles renames the database and backups of an older server. The
// write-ahead log goes first: it can hold changes the database file doesn't
// have yet, and SQLite finds it by name. If this is interrupted, the next
// start carries on.
func adoptOldFiles(dataDir string) error {
	from, to := filepath.Join(dataDir, oldDBFile), filepath.Join(dataDir, dbFile)
	if _, err := os.Stat(to); err == nil {
		return nil
	}
	if _, err := os.Stat(from); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.Rename(from+"-wal", to+"-wal"); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(from + "-shm"); err != nil && !os.IsNotExist(err) { // SQLite makes it again
		return err
	}
	var errs []error
	backups, _ := filepath.Glob(filepath.Join(dataDir, "backups", oldBackupPrefix+"*.db"))
	for _, b := range backups {
		name := backupPrefix + strings.TrimPrefix(filepath.Base(b), oldBackupPrefix)
		errs = append(errs, os.Rename(b, filepath.Join(filepath.Dir(b), name)))
	}
	// Last: once it's there, nothing above is tried again.
	return errors.Join(append(errs, os.Rename(from, to))...)
}
