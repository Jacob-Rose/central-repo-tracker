package server

import (
	"context"
	"database/sql"
	"net"
	"net/url"
	"sort"
	"strings"
)

// Remote identity. Devices report remotes as normalized URLs (host/path), but
// one repository can be reached by several: a LAN IP, a Tailscale name and an
// ssh alias for the same Gitea; GitHub paths in any case. remoteIndex maps
// every URL to one key per repository, using what the connected forges say
// about themselves plus host aliases the user confirmed. Aliases are per
// host: "jake-nas is the same server as 192.168.50.189", never per repo.

// forgeRef is one repo on a connected forge.
type forgeRef struct {
	id             int64
	account        int64
	kind           string
	host           string // the account's host
	fullName       string
	norm           string
	htmlURL        string
	defaultBranch  string
	repoID         int64
	mirror         bool
	originalURL    string // normalized; what a pull mirror mirrors
	mirrorInterval int64  // seconds
	branchesAt     int64
	lastSync       int64 // the account's
}

// Label is how the UI names the repo: its forge's host and full name.
func (f *forgeRef) Label() string { return f.host + "/" + f.fullName }

type remoteIndex struct {
	repos   []*forgeRef
	byNorm  map[string]*forgeRef           // folded norm_url
	byHost  map[string][]int64             // host (or alias) → accounts
	byName  map[int64]map[string]*forgeRef // account → folded full name
	accKind map[int64]string
	accHost map[int64]string
	ciHost  map[string]bool // paths on this host are case-insensitive
}

// Hosts whose repo paths are case-insensitive even without an account.
var caseInsensitiveHosts = []string{"github.com", "gitlab.com", "codeberg.org", "bitbucket.org", "gitea.com"}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadRemoteIndex(ctx context.Context, q querier) (*remoteIndex, error) {
	ix := &remoteIndex{
		byNorm: map[string]*forgeRef{}, byHost: map[string][]int64{}, byName: map[int64]map[string]*forgeRef{},
		accKind: map[int64]string{}, accHost: map[int64]string{}, ciHost: map[string]bool{},
	}
	for _, h := range caseInsensitiveHosts {
		ix.ciHost[h] = true
	}
	own, args := scope(ctx, ownForge) // other people's forge accounts aren't the viewer's to see
	rows, err := q.QueryContext(ctx, `SELECT a.id, a.kind, a.host, a.base_url FROM forge_accounts a WHERE 1=1`+own, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var kind, host, base string
		if err := rows.Scan(&id, &kind, &host, &base); err != nil {
			rows.Close()
			return nil, err
		}
		ix.accKind[id], ix.accHost[id] = kind, host
		if h := hostOfURL(base); h != "" {
			ix.addHost(h, id)
		}
		if host != "" {
			ix.addHost(host, id)
		}
	}
	rows.Close()
	rows, err = q.QueryContext(ctx, `SELECT h.account_id, h.host FROM forge_host_aliases h
		JOIN forge_accounts a ON a.id = h.account_id WHERE 1=1`+own, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var h string
		if err := rows.Scan(&id, &h); err != nil {
			rows.Close()
			return nil, err
		}
		ix.addHost(h, id)
	}
	rows.Close()
	for h, accs := range ix.byHost {
		for _, a := range accs {
			if ix.accKind[a] != "git" {
				ix.ciHost[h] = true
			}
		}
	}

	rows, err = q.QueryContext(ctx, `SELECT fr.id, fr.account_id, a.kind, a.host, fr.full_name, fr.norm_url, fr.html_url,
			fr.default_branch, COALESCE(fr.repo_id, 0), fr.mirror, fr.mirror_interval, fr.branches_at, a.last_sync
		FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id WHERE 1=1`+own+` ORDER BY fr.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f := &forgeRef{}
		var mirror int
		if err := rows.Scan(&f.id, &f.account, &f.kind, &f.host, &f.fullName, &f.norm, &f.htmlURL, &f.defaultBranch,
			&f.repoID, &mirror, &f.mirrorInterval, &f.branchesAt, &f.lastSync); err != nil {
			return nil, err
		}
		f.mirror = mirror == 1
		ix.repos = append(ix.repos, f)
		if _, ok := ix.byNorm[ix.fold(f.norm)]; !ok {
			ix.byNorm[ix.fold(f.norm)] = f
		}
		m := ix.byName[f.account]
		if m == nil {
			m = map[string]*forgeRef{}
			ix.byName[f.account] = m
		}
		m[ix.foldName(f.account, f.fullName)] = f
	}
	return ix, rows.Err()
}

func (ix *remoteIndex) addHost(h string, acc int64) {
	h = strings.ToLower(h)
	for _, a := range ix.byHost[h] {
		if a == acc {
			return
		}
	}
	ix.byHost[h] = append(ix.byHost[h], acc)
}

// fold lowercases the path of a normalized URL on a case-insensitive host.
func (ix *remoteIndex) fold(norm string) string {
	host, p, ok := strings.Cut(norm, "/")
	if !ok || !ix.ciHost[host] {
		return norm
	}
	return host + "/" + strings.ToLower(p)
}

func (ix *remoteIndex) foldName(acc int64, name string) string {
	if ix.accKind[acc] == "git" {
		return name
	}
	return strings.ToLower(name)
}

// Resolve maps a normalized remote URL to its repository key and, when a
// connected forge has it, that forge repo. URLs nobody knows come back as
// they are (path folded on case-insensitive hosts).
func (ix *remoteIndex) Resolve(norm string) (string, *forgeRef) {
	if norm == "" || ix == nil {
		return norm, nil
	}
	if f := ix.byNorm[ix.fold(norm)]; f != nil {
		return f.norm, f
	}
	host, p, ok := strings.Cut(norm, "/")
	if !ok {
		return norm, nil
	}
	for _, acc := range ix.byHost[host] {
		if f := ix.byName[acc][ix.foldName(acc, p)]; f != nil {
			return f.norm, f
		}
	}
	// A repo on an aliased host the forge hasn't listed (yet): still key it
	// by the account's own host, so every name for it agrees.
	for _, acc := range ix.byHost[host] {
		if ix.accKind[acc] != "git" && ix.accHost[acc] != "" {
			return ix.accHost[acc] + "/" + strings.ToLower(p), nil
		}
	}
	return ix.fold(norm), nil
}

// Label names a remote for the UI.
func (ix *remoteIndex) Label(norm string) string {
	k, f := ix.Resolve(norm)
	if f != nil {
		return f.Label()
	}
	return k
}

// forgeRepos returns the forge repos of one repo, originals before mirrors.
func (ix *remoteIndex) forgeRepos(repoID int64) []*forgeRef {
	var out []*forgeRef
	for _, f := range ix.repos {
		if f.repoID == repoID {
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return !out[i].mirror && out[j].mirror })
	return out
}

// knownHost reports whether a host is a connected forge or one of its aliases.
func (ix *remoteIndex) knownHost(h string) bool { return len(ix.byHost[h]) > 0 }

// hostOfURL is the lowercase host name of a URL (scp-like ssh URLs too),
// without port; "" for loopback hosts, which only mean something on the
// machine that wrote them (Gitea reports ssh URLs as git@localhost:… when its
// SSH_DOMAIN isn't set).
func hostOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	var h string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		h = u.Hostname()
	} else if hp, _, ok := strings.Cut(raw, ":"); ok && !strings.Contains(hp, "/") {
		if i := strings.LastIndex(hp, "@"); i >= 0 {
			hp = hp[i+1:]
		}
		h = hp
	} else {
		h = raw // a bare host, as typed into the alias form
		if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h, "]") && strings.Count(h, ":") == 1 {
			h = h[:i]
		}
	}
	h = strings.ToLower(strings.Trim(h, "[]/ "))
	if isLoopback(h) {
		return ""
	}
	return h
}

func isLoopback(h string) bool {
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
