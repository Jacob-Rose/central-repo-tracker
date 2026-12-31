//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanPath(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	own := "export PATH=\"$HOME/.local/bin:$PATH\"\n"
	for name, c := range map[string]struct{ in, want string }{
		".zshrc":        {"a\n\n# rt (repo-tracker)\n" + own + "b\n", "a\nb\n"},
		".bashrc":       {"a\n" + own, "a\n" + own},                                                                                     // the user's own line
		".profile":      {"# rt (repo-tracker)\nexport PATH=\"/opt/x:$PATH\"\n", "# rt (repo-tracker)\nexport PATH=\"/opt/x:$PATH\"\n"}, // another folder
		".bash_profile": {"a\n\n# rt (repo-tracker)\nexport PATH=\"" + bin + ":$PATH\"\n", "a\n"},
	} {
		rc := filepath.Join(home, name)
		if err := os.WriteFile(rc, []byte(c.in), 0o600); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if b, _ := os.ReadFile(rc); string(b) != c.want {
				t.Errorf("%s: got %q, want %q", name, b, c.want)
			}
		}()
	}
	if _, err := cleanPath(home, bin); err != nil {
		t.Fatal(err)
	}
}
