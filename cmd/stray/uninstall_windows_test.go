//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
)

func TestReplaceUserPath(t *testing.T) {
	const key = `Software\stray-test`
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.DeleteKey(registry.CURRENT_USER, key)
	defer k.Close()
	if err := k.SetExpandStringValue("Path", `%USERPROFILE%\go\bin;C:\Rt\;C:\other`); err != nil {
		t.Fatal(err)
	}
	if where, err := replaceUserPath(registry.CURRENT_USER, key, `c:\rt`, `C:\Stray`); err != nil || where == "" {
		t.Fatal(where, err)
	}
	if v, _, _ := k.GetStringValue("Path"); v != `%USERPROFILE%\go\bin;C:\Stray;C:\other` {
		t.Fatalf("moved: %q", v)
	}
	if where, err := replaceUserPath(registry.CURRENT_USER, key, `c:\stray`, ""); err != nil || where == "" {
		t.Fatal(where, err)
	}
	v, typ, err := k.GetStringValue("Path")
	if err != nil || v != `%USERPROFILE%\go\bin;C:\other` || typ != registry.EXPAND_SZ {
		t.Fatalf("%q type %d, %v", v, typ, err)
	}
	if where, err := replaceUserPath(registry.CURRENT_USER, key, `c:\stray`, ""); err != nil || where != "" {
		t.Fatal("second time:", where, err)
	}
}

// A copy of this test binary stands in for the daemon.
func TestStopOthersAndRemoveRunningExe(t *testing.T) {
	if os.Getenv("STRAY_TEST_SLEEP") != "" {
		time.Sleep(time.Minute)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	start := func(exe string) (*exec.Cmd, chan error) {
		if err := os.WriteFile(exe, b, 0o755); err != nil {
			t.Fatal(err)
		}
		c := exec.Command(exe, "-test.run=TestStopOthersAndRemoveRunningExe")
		c.Env = append(os.Environ(), "STRAY_TEST_SLEEP=1")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		t.Cleanup(func() { c.Process.Kill() })
		return c, done
	}
	tmp := t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	ours, theirs := filepath.Join(t.TempDir(), "stray.exe"), filepath.Join(t.TempDir(), "stray.exe")
	_, oursDone := start(ours)
	other, theirsDone := start(theirs)
	time.Sleep(time.Second)
	if err := stopOthers(ours); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oursDone:
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
	select {
	case <-theirsDone:
		t.Fatal("stopped an unrelated stray.exe")
	default:
	}

	// theirs is still running: it can be moved away, and goes once it exits.
	if err := removeExe(theirs); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(theirs); !os.IsNotExist(err) {
		t.Fatal("exe still in its folder", err)
	}
	other.Process.Kill()
	<-theirsDone
	for i := 0; ; i++ {
		if left, _ := os.ReadDir(tmp); len(left) == 0 {
			return
		} else if i == 100 {
			t.Fatal("left in the temp folder:", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
