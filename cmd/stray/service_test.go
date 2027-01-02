package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceTemplates(t *testing.T) {
	d := svcData{Exe: "/usr/bin/rt", Label: service.label, Log: "/tmp/rt.log", Env: []string{"STRAY_HOME=/x"}, EnvKV: []struct{ K, V string }{{"STRAY_HOME", "/x"}}}
	dir := t.TempDir()
	unit := filepath.Join(dir, "a", "rt.service")
	if err := writeTemplate(unit, systemdUnit, d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(unit)
	for _, want := range []string{"ExecStart=/usr/bin/rt daemon", "Environment=STRAY_HOME=/x", "WantedBy=default.target"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("unit missing %q:\n%s", want, b)
		}
	}
	plist := filepath.Join(dir, "p.plist")
	if err := writeTemplate(plist, launchdPlist, d); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(plist)
	if !strings.Contains(string(b), "<string>/usr/bin/rt</string><string>daemon</string>") || !strings.Contains(string(b), "<key>STRAY_HOME</key><string>/x</string>") {
		t.Errorf("plist:\n%s", b)
	}
}
