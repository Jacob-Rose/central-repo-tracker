package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func settingsFor(t *testing.T, st *agent.Store) *settingsUI {
	t.Helper()
	items, err := loadSettings(st)
	if err != nil {
		t.Fatal(err)
	}
	return &settingsUI{items: items}
}

func (m *settingsUI) press(keys ...string) {
	for _, k := range keys {
		m.key(k)
	}
}

// goTo selects the setting whose label ends in s.
func (m *settingsUI) goTo(t *testing.T, s string) *setting {
	t.Helper()
	m.cur = slices.IndexFunc(m.items, func(it *setting) bool { return strings.HasSuffix(it.label, s) })
	if m.cur < 0 {
		t.Fatalf("no setting %q", s)
	}
	return m.items[m.cur]
}

func TestSettings(t *testing.T) {
	st, dir := setup(t)
	code, own := filepath.Join(dir, "code"), filepath.Join(dir, "own")
	repo := filepath.Join(code, "repo")
	st.AddRoot(agent.Root{Path: code, Privacy: proto.PrivacyPaths, VolumeUUID: "u1", VolumeRoot: dir})
	st.AddRoot(agent.Root{Path: own, Privacy: proto.PrivacyPaths})
	st.SetOverride(repo, proto.PrivacyOff)
	st.SetOverride(own, proto.PrivacyStats) // what counts for the root itself

	m := settingsFor(t, st)
	if s := m.goTo(t, "own"); s.value != "stats" {
		t.Errorf("a root with an override shows %q", s.value)
	}
	m.press(keyLeft, keyLeft)
	m.goTo(t, "code")
	m.press(keyLeft)
	m.goTo(t, "repo")
	m.press(keyRight, keyRight, keyRight, keyRight, keyRight) // stops at the last
	m.goTo(t, "Never name these files")
	m.press(keyEnter, "[", keyEnter)
	if !m.editing || m.msg == "" {
		t.Error("a broken pattern was taken")
	}
	m.press(keyBack, "*", ".", "q", keyEnter)
	m.goTo(t, "Install updates")
	m.press(" ")

	if rs, _ := st.Roots(); rs[0].Privacy != proto.PrivacyPaths || st.Get("auto_update") != "" {
		t.Error("changed before saving")
	}
	m.press("q")
	if m.done || !m.asking {
		t.Fatal("left without asking about unsaved changes")
	}
	m.press("y")
	if !m.done || m.saved != 5 {
		t.Errorf("done %v, saved %d: %s", m.done, m.saved, m.msg)
	}
	rs, _ := st.Roots()
	if rs[0] != (agent.Root{Path: code, Privacy: proto.PrivacyMeta, VolumeUUID: "u1", VolumeRoot: dir}) || rs[1].Privacy != proto.PrivacyPaths {
		t.Errorf("roots: %+v", rs)
	}
	if ov, _ := st.Overrides(); len(ov) != 1 || ov[own] != proto.PrivacyMeta {
		t.Errorf("overrides: %v", ov)
	}
	if st.Get("deny_extra") != "*.q" || st.Get("auto_update") != "off" {
		t.Errorf("config: %q %q", st.Get("deny_extra"), st.Get("auto_update"))
	}

	// No, and ctrl-c even while typing, save nothing.
	m = settingsFor(t, st)
	m.press(keyRight, "q", "n")
	m2 := settingsFor(t, st)
	m2.press(keyRight)
	m2.goTo(t, "Never name these files")
	m2.press(keyEnter, "x", keyCtrlC)
	if rs, _ := st.Roots(); !m.done || !m2.done || rs[0].Privacy != proto.PrivacyMeta || st.Get("deny_extra") != "*.q" {
		t.Error("saved after all")
	}
}

func TestSettingsFitTheWindow(t *testing.T) {
	st, dir := setup(t)
	for i := range 40 {
		st.AddRoot(agent.Root{Path: filepath.Join(dir, strings.Repeat("long", 20), string(rune('A'+i))+"\x1b[2J"), Privacy: proto.PrivacyPaths})
	}
	m := settingsFor(t, st)
	strip := strings.NewReplacer(sgrBold, "", sgrDim, "", sgrReverse, "", sgrReset, "")
	for _, size := range [][2]int{{80, 24}, {30, 10}, {200, 100}, {20, 2}} {
		for m.cur = range m.items {
			lines := m.view(size[0], size[1])
			if len(lines) > size[1] {
				t.Fatalf("%v: %d lines", size, len(lines))
			}
			selected := false
			for _, l := range lines {
				selected = selected || strings.Contains(l, sgrReverse)
				if l = strip.Replace(l); len([]rune(l)) > size[0] || strings.Contains(l, "\x1b") {
					t.Fatalf("%v: line %q", size, l)
				}
			}
			if !selected {
				t.Fatalf("%v: setting %d is out of view", size, m.cur)
			}
		}
	}
}

func TestFitPath(t *testing.T) {
	for in, want := range map[string]string{"~/code": "~/code", "  ~/code/long/app": "  …long/app", "~/code/long/app": "…e/long/app"} {
		if got := fitPath(in, 11); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestDecodeKeys(t *testing.T) {
	for _, c := range []struct {
		in    string
		flush bool
		keys  []string
		rest  string
	}{
		{"\x1b[A\x1bOBq\r", false, []string{keyUp, keyDown, "q", keyEnter}, ""},
		{"\x1b[1;5C\x1b[3~", false, []string{keyRight}, ""},
		{"j\x1b", false, []string{"j"}, "\x1b"},
		{"\x1b", true, []string{keyEsc}, ""},
		{"\x1b[", false, nil, "\x1b["},
		{"é\xc3", false, []string{"é"}, "\xc3"},
		{"\x7f\x03\x15", false, []string{keyBack, keyCtrlC, keyCtrlU}, ""},
	} {
		keys, rest := decodeKeys([]byte(c.in), c.flush)
		if !slices.Equal(keys, c.keys) || string(rest) != c.rest {
			t.Errorf("%q: %q, rest %q", c.in, keys, rest)
		}
	}
}
