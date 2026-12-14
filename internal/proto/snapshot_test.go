package proto

import (
	"encoding/json"
	"testing"
)

func sample() Snapshot {
	return Snapshot{
		Schema:      SchemaVersion,
		CheckoutKey: "c_1",
		Kind:        KindMain,
		Privacy:     PrivacyPaths,
		RepoHints:   RepoHints{RootCommits: []string{"b", "a"}, Remotes: []Remote{{"origin", "github.com/x/y"}, {"home", "git.home/x/y"}}},
		Head:        Head{Branch: "main", OID: "abc"},
		Counts:      Counts{Unstaged: 2},
		Files:       []FileEntry{{Path: "z.go", XY: ".M"}, {Path: "a.go", XY: ".M"}},
		DirtySince:  1000,
		ObservedAt:  2000,
	}
}

func TestStateHashIgnoresVolatileFields(t *testing.T) {
	a, b := sample(), sample()
	b.ObservedAt, b.LastActivity = 9999, 8888
	ha, _ := a.StateHash()
	hb, _ := b.StateHash()
	if ha != hb {
		t.Fatalf("hash changed with only volatile fields: %s vs %s", ha, hb)
	}
}

func TestStateHashIsOrderIndependent(t *testing.T) {
	a, b := sample(), sample()
	b.Files[0], b.Files[1] = b.Files[1], b.Files[0]
	b.RepoHints.RootCommits = []string{"a", "b"}
	ha, _ := a.StateHash()
	hb, _ := b.StateHash()
	if ha != hb {
		t.Fatal("hash depends on slice order")
	}
}

func TestStateHashDetectsRealChange(t *testing.T) {
	a, b := sample(), sample()
	b.Counts.Staged = 1
	ha, _ := a.StateHash()
	hb, _ := b.StateHash()
	if ha == hb {
		t.Fatal("hash did not change when state changed")
	}
}

func TestStateHashDoesNotMutateCaller(t *testing.T) {
	s := sample()
	_, _ = s.StateHash()
	if s.ObservedAt != 2000 || s.Files[0].Path != "z.go" {
		// Files shares a backing array, so sorting inside StateHash would leak.
		t.Fatalf("StateHash mutated its receiver: %+v", s)
	}
}

func TestValidatePrivacy(t *testing.T) {
	s := sample()
	s.Privacy = PrivacyMeta
	if err := s.Validate(); err == nil {
		t.Fatal("files at meta level must be rejected")
	}
	s = sample()
	one := 1
	s.Files[0].Added = &one
	if err := s.Validate(); err == nil {
		t.Fatal("diffstat at paths level must be rejected")
	}
	s = sample()
	s.Privacy = PrivacyOff
	if err := s.Validate(); err == nil {
		t.Fatal("privacy=off must never be sent")
	}
	if err := sample().Validate(); err != nil {
		t.Fatalf("valid snapshot rejected: %v", err)
	}
}

func TestPrivacyLowerNeverRaises(t *testing.T) {
	if got := PrivacyMeta.Lower(PrivacyStats); got != PrivacyMeta {
		t.Fatalf("override raised level to %s", got)
	}
	if got := PrivacyStats.Lower(PrivacyOff); got != PrivacyOff {
		t.Fatalf("override failed to lower: %s", got)
	}
}

func TestPrivacyJSONRoundTrip(t *testing.T) {
	b, _ := json.Marshal(sample())
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if s.Privacy != PrivacyPaths {
		t.Fatalf("got %s", s.Privacy)
	}
}
