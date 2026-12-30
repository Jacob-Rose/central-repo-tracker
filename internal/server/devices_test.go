package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

// A device that enrolls and never checks in still shows its agent version,
// and the devices page says it never connected instead of "0s ago".
func TestEnrollRecordsVersionAndNeverConnected(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("a", proto.PrivacyPaths)

	var ver string
	if err := h.srv.DB.QueryRow(`SELECT agent_version FROM devices`).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != version.Version {
		t.Fatalf("agent_version after enroll = %q, want %q", ver, version.Version)
	}

	web := h.login()
	if page := h.get(web, "/devices"); !strings.Contains(page, "never connected") {
		t.Fatal("devices page should say a freshly enrolled device never connected")
	}

	// Any later contact moves last_seen past created_at.
	if _, err := h.srv.DB.Exec(`UPDATE devices SET created_at = created_at - 60`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.cl.Heartbeat(context.Background(), d.st, nil); err != nil {
		t.Fatal(err)
	}
	if page := h.get(web, "/devices"); strings.Contains(page, "never connected") {
		t.Fatal("a device that sent a heartbeat is not 'never connected'")
	}
}

// The heartbeat hands agents the user's forge namespaces (login, opted-in
// orgs, under every host name), and the agent keeps them for discovery.
func TestHeartbeatSendsOwners(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d := h.device("a", proto.PrivacyPaths)
	db := h.srv.DB
	res, err := db.Exec(`INSERT INTO forge_accounts (kind, base_url, host, username, token_enc, created_at) VALUES ('gitea', 'https://git.home.lan', 'git.home.lan', 'Me', x'', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	acc, _ := res.LastInsertId()
	for _, q := range []string{
		`INSERT INTO forge_host_aliases (account_id, host, source) VALUES (?, 'nas.tail', 'user')`,
		`INSERT INTO forge_account_owners (account_id, owner, include, repos) VALUES (?, 'Games', 1, 3)`,
		`INSERT INTO forge_account_owners (account_id, owner, include, repos) VALUES (?, 'notmine', 0, 5)`,
	} {
		if _, err := db.Exec(q, acc); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := d.cl.Heartbeat(context.Background(), d.st, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "git.home.lan/games,git.home.lan/me,nas.tail/games,nas.tail/me"
	if got := strings.Join(resp.Owners, ","); got != want {
		t.Fatalf("owners = %s, want %s", got, want)
	}
	if got := strings.Join(d.st.Owners(), ","); got != want {
		t.Fatalf("agent stored owners = %s, want %s", got, want)
	}
}
