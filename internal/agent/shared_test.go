package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSharedKey(t *testing.T) {
	// The same drive mounted in two places, and another drive.
	a, b, other := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, id := range map[string]string{a: "one", b: "one", other: "two"} {
		if err := os.WriteFile(filepath.Join(dir, volumeMarker), []byte(`{"uuid":"`+id+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := func(mount string, rel ...string) string {
		return sharedKeyAt(mount, filepath.Join(append([]string{mount}, rel...)...))
	}
	k := key(a, "code", "app")
	if k == "" || k != key(b, "code", "app") {
		t.Errorf("one folder, two keys: %q, %q", k, key(b, "code", "app"))
	}
	if k == key(a, "code", "app2") || k == key(other, "code", "app") {
		t.Error("different folders share a key")
	}
	if got := sharedKeyAt(a, filepath.Join(b, "code")); got != "" {
		t.Errorf("a path off the drive has key %q", got)
	}
	if got := key(t.TempDir(), "code"); got != "" {
		t.Errorf("an unmarked drive gives key %q", got)
	}
}
