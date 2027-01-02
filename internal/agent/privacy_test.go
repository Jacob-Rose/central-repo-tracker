package agent

import (
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// An agent from when meta was the default sends file names after updating,
// except where a level was chosen; choosing meta afterwards sticks.
func TestRaiseDefaultPrivacy(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		st, err := OpenStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	levels := func(st *Store) map[string]proto.PrivacyLevel {
		rs, err := st.Roots()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]proto.PrivacyLevel{}
		for _, r := range rs {
			m[r.Path] = r.Privacy
		}
		return m
	}

	st := open()
	st.AddRoot(Root{Path: "/code", Privacy: proto.PrivacyMeta})
	st.AddRoot(Root{Path: "/stats", Privacy: proto.PrivacyStats})
	st.AddRoot(Root{Path: "/off", Privacy: proto.PrivacyOff})
	st.SetOverride("/code/quiet", proto.PrivacyMeta)
	st.Unset("default_privacy") // as an older agent left it
	st.Close()

	st = open()
	if m := levels(st); m["/code"] != proto.PrivacyPaths || m["/stats"] != proto.PrivacyStats || m["/off"] != proto.PrivacyOff {
		t.Errorf("after the update: %v", m)
	}
	if ov, _ := st.Overrides(); ov["/code/quiet"] != proto.PrivacyMeta {
		t.Errorf("override changed: %v", ov)
	}
	st.AddRoot(Root{Path: "/later", Privacy: proto.PrivacyMeta})
	st.Close()

	st = open()
	defer st.Close()
	if m := levels(st); m["/later"] != proto.PrivacyMeta {
		t.Errorf("a level chosen since was raised: %v", m)
	}
}
