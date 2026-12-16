package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/fixtures"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// subRepo is a repo with an initialized submodule at vendor/sub, each with
// the given origin URL.
func subRepo(t *testing.T, superURL, subURL string) (root, super, sub string) {
	t.Helper()
	fixtures.Isolate(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	super = fixtures.Submodule(t, root, "app")
	sub = filepath.Join(super, "vendor", "sub")
	fixtures.Git(t, super, "remote", "add", "origin", superURL)
	fixtures.Git(t, sub, "remote", "set-url", "origin", subURL)
	return root, super, sub
}

func discovered(t *testing.T, root string, owners []string) map[string]Found {
	t.Helper()
	d := Discover(context.Background(), []Root{{Path: root, Privacy: proto.PrivacyMeta}}, owners)
	m := map[string]Found{}
	for _, f := range d.Checkouts {
		m[f.Path] = f
	}
	return m
}

func TestDiscoverTracksOwnedSubmodules(t *testing.T) {
	root, super, sub := subRepo(t, "git@github.com:someone/app.git", "https://github.com/Me/lib.git")

	got := discovered(t, root, []string{"github.com/me"})
	f, ok := got[sub]
	if !ok {
		t.Fatalf("owned submodule not found; got %v", got)
	}
	if f.Kind != proto.KindMain || f.Super != super {
		t.Errorf("submodule found as %+v", f)
	}
	if _, ok := got[super]; !ok {
		t.Error("superproject missing")
	}

	// Someone else's submodule stays out.
	if _, ok := discovered(t, root, []string{"github.com/other"})[sub]; ok {
		t.Error("submodule owned by someone else was tracked")
	}
}

func TestDiscoverSubmoduleFallsBackToSuperprojectOwner(t *testing.T) {
	// No owners from the server: a submodule counts as ours when it lives
	// under the same host/owner as its superproject.
	root, _, sub := subRepo(t, "git@github.com:me/app.git", "https://github.com/ME/lib")
	if _, ok := discovered(t, root, nil)[sub]; !ok {
		t.Error("submodule under the superproject's owner not tracked")
	}

	root, _, sub = subRepo(t, "git@github.com:me/app.git", "https://github.com/torvalds/lib")
	if _, ok := discovered(t, root, nil)[sub]; ok {
		t.Error("third-party submodule tracked")
	}
}

func TestDiscoverSkipsUninitializedSubmodules(t *testing.T) {
	root, super, sub := subRepo(t, "git@github.com:me/app.git", "git@github.com:me/lib.git")
	fixtures.Git(t, super, "submodule", "--quiet", "deinit", "-f", "vendor/sub")
	if _, ok := discovered(t, root, []string{"github.com/me"})[sub]; ok {
		t.Error("uninitialized submodule tracked")
	}
}

func TestStoreOwners(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := st.Owners(); got != nil {
		t.Fatalf("fresh store owners = %v", got)
	}
	if ch, _ := st.SetOwners([]string{"github.com/me", "git.home.lan/me"}); !ch {
		t.Error("first set not reported as a change")
	}
	if ch, _ := st.SetOwners([]string{"github.com/me", "git.home.lan/me"}); ch {
		t.Error("same list reported as a change")
	}
	if got := st.Owners(); len(got) != 2 || got[1] != "git.home.lan/me" {
		t.Errorf("owners = %v", got)
	}
	if ch, _ := st.SetOwners(nil); !ch || st.Owners() != nil {
		t.Error("clearing owners failed")
	}
}
