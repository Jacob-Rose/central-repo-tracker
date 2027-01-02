package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/stray/internal/fixtures"
)

func TestMoveState(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "XDG_STATE_HOME", "APPDATA"} {
		t.Setenv(k, home)
	}
	t.Setenv("STRAY_HOME", "")
	old, _ := stateDir(oldStateFolder)
	dir, _ := stateDir(stateFolder)
	at := func(want string) {
		t.Helper()
		if got, err := HomeDir(); err != nil || got != want {
			t.Fatalf("HomeDir = %s, %v; want %s", got, err, want)
		}
	}
	at(dir) // a new install
	if StateToMove() {
		t.Error("nothing there to move")
	}

	st, err := OpenStore(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set("server_url", "https://x"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	at(old) // until it's moved
	if err := MoveState(); err != nil {
		t.Fatal(err)
	}
	at(dir)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old folder is still there: %v", err)
	}
	if st, err = OpenStore(dir); err != nil {
		t.Fatal(err)
	}
	if got := st.Get("server_url"); got != "https://x" {
		t.Errorf("lost the enrollment: %q", got)
	}
	st.Close()

	// Data in the new place is never replaced.
	fixtures.Write(t, filepath.Join(old, dbFile), "older")
	at(dir)
	if StateToMove() {
		t.Error("would replace newer data")
	}
}

func TestOldFileNames(t *testing.T) {
	dir := t.TempDir()
	fixtures.Write(t, filepath.Join(dir, oldRepoFileName), "ignore: true\n")
	if rf := ReadRepoFile(dir); rf == nil || rf.Privacy == nil {
		t.Error("a repo that opted out would be reported")
	}
	fixtures.Write(t, filepath.Join(dir, RepoFileName), "name: x\n")
	if rf := ReadRepoFile(dir); rf == nil || rf.Name != "x" || rf.Privacy != nil {
		t.Errorf("the new name should win: %+v", rf)
	}

	fixtures.Write(t, filepath.Join(dir, oldVolumeMarker), `{"uuid":"u1"}`)
	if got := readVolume(dir); got != "u1" {
		t.Fatalf("drive ID %q", got)
	}
	for _, f := range []string{volumeMarker, oldVolumeMarker} { // other computers may know either
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != `{"uuid":"u1"}` {
			t.Errorf("%s: %s, %v", f, b, err)
		}
	}

	fixtures.Write(t, filepath.Join(dir, oldMarkerFile), `{"tool":"claude"}`)
	if m := ReadMarker(dir); m == nil || m.Tool != "claude" {
		t.Errorf("tag: %+v", m)
	}
	if _, err := os.Stat(filepath.Join(dir, oldMarkerFile)); !os.IsNotExist(err) {
		t.Error("the old tag is still there")
	}
}
