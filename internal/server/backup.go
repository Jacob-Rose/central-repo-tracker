package server

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Backups: copying a live SQLite file (with its WAL) can catch it mid-write,
// so once a day the server writes a consistent copy with VACUUM INTO to
// <data>/backups/stray-YYYY-MM-DD.db, keeping the newest BackupKeep. Backing
// up the data folder (Hyper Backup, snapshots) then always has a good copy.

const BackupKeep = 7

func (s *Server) dailyBackup(ctx context.Context) {
	if s.DataDir == "" || s.Offline {
		return
	}
	dir := filepath.Join(s.DataDir, "backups")
	name := filepath.Join(dir, backupPrefix+time.Now().Format("2006-01-02")+".db")
	if _, err := os.Stat(name); err == nil {
		return // already done today
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.Log.Warn("backup", "err", err)
		return
	}
	tomorrow := time.Now().Truncate(24 * time.Hour).Add(24 * time.Hour)
	var jobErr error
	done := s.jobs.start("backup")
	defer func() { done(jobErr, tomorrow) }()
	tmp := name + ".tmp"
	_ = os.Remove(tmp)
	if _, err := s.DB.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		jobErr = err
		if ctx.Err() == nil { // else stopping: the next start makes it
			s.Log.Warn("backup", "err", err)
		}
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, name); err != nil {
		jobErr = err
		s.Log.Warn("backup", "err", err)
		return
	}
	old, _ := filepath.Glob(filepath.Join(dir, backupPrefix+"*.db"))
	sort.Strings(old)
	for len(old) > BackupKeep {
		_ = os.Remove(old[0])
		old = old[1:]
	}
	s.Log.Info("backup written", "file", name)
}
