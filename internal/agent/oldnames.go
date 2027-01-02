package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The app used to be called repo-tracker. This is what moves its files over
// from then; `stray update` and the installers start it (cmd/stray/rename.go).
const (
	stateFolder    = "stray"
	oldStateFolder = "repo-tracker"

	oldRepoFileName = ".repo-tracker.yml"
	oldVolumeMarker = ".repo-tracker-volume"
	oldMarkerFile   = "repo-tracker.json"
)

// oldState is the state folder's old place, when the data is still there.
func oldState() string {
	if os.Getenv("STRAY_HOME") != "" {
		return ""
	}
	dir, err1 := stateDir(stateFolder)
	old, err2 := stateDir(oldStateFolder)
	if err1 != nil || err2 != nil || HasData(dir) || !HasData(old) {
		return ""
	}
	return old
}

// StateToMove reports whether MoveState has something to do.
func StateToMove() bool { return oldState() != "" }

// MoveState moves the state folder to its new name, as a whole or not at all:
// until it's done, HomeDir keeps answering with the old one. The daemon must
// not be running.
func MoveState() error {
	old := oldState()
	if old == "" {
		return nil
	}
	dir, err := stateDir(stateFolder)
	if err != nil {
		return err
	}
	_ = os.Remove(dir) // only when empty
	for i := 0; ; i++ {
		// Windows refuses while a program that just ended, or a virus scanner,
		// still has a file open.
		if err = os.Rename(old, dir); err == nil {
			return nil
		}
		if i == 20 {
			return fmt.Errorf("the saved data stays in %s: %w", old, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// adoptVolumeMarker gives a drive marked under the old name the new marker,
// with the same ID. The old one stays: other computers may still look for it.
func adoptVolumeMarker(mount string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(mount, oldVolumeMarker))
	if err == nil {
		_ = os.WriteFile(filepath.Join(mount, volumeMarker), b, 0o644)
	}
	return b, err
}
