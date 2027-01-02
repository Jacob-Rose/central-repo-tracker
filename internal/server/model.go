package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Severity orders how much a checkout needs attention.
type Severity int

const (
	SevClean Severity = iota
	SevInfo
	SevWarn
	SevAlert
)

func (s Severity) Class() string {
	return [...]string{"clean", "info", "warn", "alert"}[s]
}

type Badge struct {
	Text  string
	Class string // clean|info|warn|alert|muted
	Title string
}

type Device struct {
	ID, Name, OS, Arch, AgentVersion string
	LastSeen, CreatedAt              int64
	QueueDepth                       int
	Revoked                          bool
	UserID                           int64
	Owner                            string // its user, for admins
	Private                          bool   // never shown to other members
}

func (d Device) Stale() bool { return time.Since(time.Unix(d.LastSeen, 0)) > StaleAfter }

// NeverConnected reports a device that enrolled but has not contacted the
// server since: no upload, heartbeat or hint poll (each moves last_seen).
func (d Device) NeverConnected() bool { return d.LastSeen <= d.CreatedAt }

type Checkout struct {
	ID         int64
	DeviceID   string
	DeviceName string // for admins, other people's as "user/device"
	UserID     int64  // the device's owner
	DeviceLast int64
	Key        string
	RepoID     int64
	Kind       string
	ParentKey  string
	Name       string
	Path       string
	Branch     string
	Status     string
	Landed     bool // deleted after its branch landed: last snapshot's work isn't lost
	MergedPR   int  // pull request merged at its current commit (see markMerged); 0 = none known
	ObservedAt int64
	DirtySince int64
	LastAct    int64
	AgentTool  string
	Snap       proto.Snapshot
	Refs       []proto.Branch
	Remotes    []proto.RemoteInfo // as this device sees them (main checkouts)
	FetchedAt  int64
	RefsAt     int64                // when Refs, Remotes and FetchedAt were read,
	refsFrom   string               // and by which device (see mergeShared)
	Base       *proto.BranchBase    // of the current branch; nil if unknown (see readRepo)
	OnRemotes  []proto.BranchRemote // the remotes that have the current branch (see readRepo)
	hasRemote  bool                 // its repo has a remote (see readRepo)
	// Forge compares the current branch with every connected forge that
	// hosts one of its remotes, the tracked one first.
	Forge []*ForgeCompare

	// What each remote (by this device's name for it) points at: a key
	// shared by every URL of one repository, and its display name.
	remoteKey   map[string]string
	remoteLabel map[string]string

	Other  bool       // someone else's, which they share: see copyRow.checkout
	shared *PersonRow // its state as shown to others (Other only)

	Children []*Checkout // linked worktrees (main checkouts only)

	// A copy on a drive several devices use (see mergeShared).
	SharedKey  string
	SharedWith []Sharer // the other devices that have it
	SubjectID  int64    // names the copy in attention items; 0 = ID
	Gone       bool     // deleted from the drive itself
	UpdatedAt  int64
	aliases    []string // device/key of the other devices' rows
}

// ForgeCompare is the forge-side view of the checkout's current branch.
type ForgeCompare struct {
	Remote      string // this device's name for it
	Forge       string // e.g. "github.com/me/repo"
	Branch      string
	OID         string
	InSync      bool
	LocalAhead  int // commits only on this machine
	LocalBehind int // commits on the forge this machine lacks
	Known       bool
	Missing     bool // branch does not exist on the forge
}

// resolveRemotes records what each of the checkout's remotes points at.
func (c *Checkout) resolveRemotes(ix *remoteIndex) {
	c.remoteKey, c.remoteLabel = map[string]string{}, map[string]string{}
	add := func(name, url string) {
		if url == "" {
			return
		}
		k, f := ix.Resolve(url)
		c.remoteKey[name] = k
		if f != nil {
			c.remoteLabel[name] = f.Label()
		} else {
			c.remoteLabel[name] = url // as the device wrote it, not folded
		}
	}
	for _, r := range c.Snap.RepoHints.Remotes {
		add(r.Name, r.URL)
	}
	for _, r := range c.Remotes {
		add(r.Name, r.URL)
	}
}

// DeviceStale reports whether no device that has this copy reported recently.
func (c *Checkout) DeviceStale() bool {
	_, at := c.lastSeenOn()
	return time.Since(time.Unix(at, 0)) > StaleAfter
}

// LocalOnlyBranches are the branches on no remote that have commits beyond
// the default branch, as far as is known.
func (c *Checkout) LocalOnlyBranches() []string {
	var out []string
	for _, b := range c.Refs {
		if (b.Upstream == "" || b.UpstreamGone) && b.LocalOnly() {
			out = append(out, b.Name)
		}
	}
	return out
}

// Badges summarize a checkout's state, worst first.
func (c *Checkout) Badges() []Badge {
	if c.shared != nil {
		return c.shared.Badges
	}
	s := &c.Snap
	var b []Badge
	add := func(class, text, title string) { b = append(b, Badge{Text: text, Class: class, Title: title}) }
	switch c.Status {
	case "deleted":
		if c.Landed {
			add("muted", "landed", "removed after its branch landed on the default branch")
		} else {
			add("muted", "deleted", "no longer on this device")
		}
	case "offline":
		add("muted", "offline", "its drive is not plugged in")
	}
	if s.Error != "" {
		add("alert", "⚠ error", s.Error)
	}
	if s.Worktree != nil && s.Worktree.Missing {
		add("alert", "⌀ dir missing", "worktree directory is gone")
	}
	if s.Op != "" {
		add("alert", "⚠ "+s.Op, s.Op+" in progress")
	}
	if s.Counts.Conflicted > 0 {
		add("alert", fmt.Sprintf("%d conflicted", s.Counts.Conflicted), c.filesTitle("", s.ConflictedText()))
	}
	if d := dirtyText(s.Counts); d != "" {
		cls := "warn"
		if c.DirtySince > 0 && time.Since(time.Unix(c.DirtySince, 0)) > 72*time.Hour {
			cls = "alert"
		}
		title := ""
		if c.DirtySince > 0 {
			title = "uncommitted since " + time.Unix(c.DirtySince, 0).Format("2006-01-02 15:04")
		}
		text := "● " + d
		if c.DirtySince > 0 {
			text += " · " + Age(c.DirtySince)
		}
		add(cls, text, c.filesTitle(title, s.DirtyText()))
	}
	pushed, ahead := proto.PushedWithoutUpstream(s, c.Base, c.OnRemotes)
	if u := s.Upstream; u != nil {
		pushed = u.Remote
		if u.Ahead > 0 {
			add("warn", fmt.Sprintf("↑%d unpushed", u.Ahead), "commits not pushed to "+u.Ref)
		}
		if u.Gone {
			title := u.GoneText(c.Base)
			if c.Base != nil && c.Base.Ahead > 0 && u.Remote != "" {
				title += "\nTo push it again: git push -u " + u.Remote + " HEAD"
			}
			add("warn", "upstream gone", title)
		}
	} else if ahead > 0 {
		add("warn", fmt.Sprintf("↑%d unpushed", ahead), "commits not pushed to "+pushed)
	} else if proto.NeverPushed(s, c.hasRemote, c.Base, c.OnRemotes) {
		add("warn", "branch never pushed", "")
	}
	for _, f := range c.Forge {
		if f.Known && !f.InSync && f.LocalBehind > 0 {
			add("info", fmt.Sprintf("↓%d behind %s", f.LocalBehind, hostOf(f.Forge)), f.Forge+" has commits this machine lacks")
		}
	}
	// Pushed to one remote but not to another (e.g. a Gitea mirror). The
	// upstream's, or what stands in for it, is covered by the badges above.
	for _, rs := range c.RemoteStatuses() {
		if pushed != "" && (pushed == rs.Name || rs.Key() == c.remoteKey[pushed]) {
			continue // that remote, or another name for the same repository
		}
		if rs.Lags(s, c.Base, c.OnRemotes) {
			add("info", rs.Head+" "+rs.Name, rs.Title())
		}
	}
	lo := c.LocalOnlyBranches()
	if c.hasRemote {
		lo = localOnlyExcludingHead(c) // the badges above speak for the current one
	}
	if len(lo) > 0 {
		add("info", fmt.Sprintf("%d local-only branch%s", len(lo), plural(len(lo), "", "es")), strings.Join(lo, ", "))
	}
	if s.Stash != nil {
		add("info", fmt.Sprintf("≡ %d stash", s.Stash.Count), "")
	}
	if c.Status == "live" && c.DeviceStale() {
		_, at := c.lastSeenOn()
		add("muted", "last seen "+Age(at)+" ago", "device has not reported recently")
	}
	if len(b) == 0 {
		add("clean", "✓ clean", "")
	}
	return b
}

// filesTitle completes a badge's tooltip with the files it counts, or with why
// they aren't named.
func (c *Checkout) filesTitle(title, files string) string {
	n := c.Snap.Counts
	n.Redacted = 0 // never named, at any level
	if files == "" && n.Dirty() && c.Status == "live" && c.Snap.Privacy < proto.PrivacyPaths {
		files = "File names aren't sent from here (privacy: " + c.Snap.Privacy.String() + ").\nTo see them, run in this folder on " + c.DeviceName + ": stray privacy . paths"
	}
	if title != "" && files != "" {
		title += "\n"
	}
	return title + files
}

func (c *Checkout) Severity() Severity {
	if c.Status == "deleted" {
		return SevClean
	}
	sev := SevClean
	for _, b := range c.Badges() {
		switch b.Class {
		case "alert":
			return SevAlert
		case "warn":
			sev = max(sev, SevWarn)
		case "info":
			sev = max(sev, SevInfo)
		}
	}
	return sev
}

func dirtyText(c proto.Counts) string {
	var p []string
	if c.Staged > 0 {
		p = append(p, fmt.Sprintf("%d staged", c.Staged))
	}
	if c.Unstaged > 0 {
		p = append(p, fmt.Sprintf("%d modified", c.Unstaged))
	}
	if c.Untracked > 0 {
		p = append(p, fmt.Sprintf("%d untracked", c.Untracked))
	}
	if c.Redacted > 0 {
		p = append(p, fmt.Sprintf("%d hidden", c.Redacted))
	}
	return strings.Join(p, ", ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func hostOf(u string) string {
	h, _, _ := strings.Cut(u, "/")
	return h
}

// Age renders "5m", "3h", "4d" since a unix time.
func Age(unix int64) string {
	if unix == 0 {
		return "never"
	}
	d := time.Since(time.Unix(unix, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 60*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dmo", int(d.Hours()/24/30))
	}
}

// --- loading ---

func (s *Server) loadDevices(ctx context.Context, includeRevoked bool) ([]Device, error) {
	q := `SELECT d.id, d.name, d.os, d.arch, d.agent_version, d.last_seen, d.created_at, d.queue_depth, d.revoked_at IS NOT NULL,
			COALESCE(d.user_id, 0), COALESCE(u.username, ''), d.private
		FROM devices d LEFT JOIN users u ON u.id = d.user_id WHERE 1=1`
	if !includeRevoked {
		q += ` AND d.revoked_at IS NULL`
	}
	own, args := scope(ctx, ownDevice)
	rows, err := s.DB.QueryContext(ctx, q+own+` ORDER BY d.name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Name, &d.OS, &d.Arch, &d.AgentVersion, &d.LastSeen, &d.CreatedAt, &d.QueueDepth, &d.Revoked,
			&d.UserID, &d.Owner, &d.Private); err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, rows.Err()
}

// deviceLabelSQL is a device's name, with its owner in front when an admin
// (the ? is labelViewer) looks at someone else's.
const deviceLabelSQL = `CASE WHEN COALESCE(?, d.user_id) != d.user_id THEN COALESCE(u.username || '/', '') ELSE '' END || d.name`

// labelViewer is nil for background jobs: they use plain names.
func labelViewer(ctx context.Context) any {
	if u := viewer(ctx); u != nil {
		return u.ID
	}
	return nil
}

// loadCheckouts returns checkouts the viewer owns (all of them for admins
// and background jobs) (optionally for one repo), with refs and
// linked worktrees nested under their main checkout.
func (s *Server) loadCheckouts(ctx context.Context, repoID int64, includeDeleted bool) ([]*Checkout, error) {
	q := `SELECT c.id, c.device_id, ` + deviceLabelSQL + `, COALESCE(d.user_id, 0), d.last_seen, c.key, COALESCE(c.repo_id, 0), c.kind, c.parent_key, c.name,
			c.display_path, c.branch, c.status, c.landed, c.observed_at, c.dirty_since, c.last_activity, c.agent_tool, c.state,
			COALESCE(r.branches, ''), COALESCE(r.remotes, '[]'), COALESCE(r.fetched_at, 0), COALESCE(r.observed_at, 0),
			c.shared_key, c.gone, c.updated_at
		FROM checkouts c
		JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		LEFT JOIN users u ON u.id = d.user_id
		LEFT JOIN repo_refs r ON r.device_id = c.device_id AND r.checkout_key = c.key
		WHERE 1=1`
	own, ownArgs := scope(ctx, ownDevice)
	q += own
	args := append([]any{labelViewer(ctx)}, ownArgs...)
	if repoID != 0 {
		// And other devices' rows for the same copies, wherever they are filed.
		q += ` AND (c.repo_id = ? OR c.shared_key IN (SELECT shared_key FROM checkouts WHERE repo_id = ? AND shared_key != ''))`
		args = append(args, repoID, repoID)
	}
	if !includeDeleted {
		// A shared copy deleted on one device is needed to outrank the others.
		q += ` AND (c.status != 'deleted' OR c.shared_key != '')`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY d.name, c.display_path`, args...)
	if err != nil {
		return nil, err
	}
	var all []*Checkout
	for rows.Next() {
		c := &Checkout{}
		var state, refs, remotes string
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.DeviceName, &c.UserID, &c.DeviceLast, &c.Key, &c.RepoID, &c.Kind, &c.ParentKey,
			&c.Name, &c.Path, &c.Branch, &c.Status, &c.Landed, &c.ObservedAt, &c.DirtySince, &c.LastAct, &c.AgentTool, &state, &refs,
			&remotes, &c.FetchedAt, &c.RefsAt, &c.SharedKey, &c.Gone, &c.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(state), &c.Snap)
		if refs != "" {
			_ = json.Unmarshal([]byte(refs), &c.Refs)
		}
		_ = json.Unmarshal([]byte(remotes), &c.Remotes)
		c.refsFrom = c.DeviceID
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	all = mergeShared(all)
	mains := copiesByKey(all)
	for _, c := range all {
		c.readRepo(c.mainIn(mains))
	}
	all = slices.DeleteFunc(all, func(c *Checkout) bool {
		return repoID != 0 && c.RepoID != repoID || !includeDeleted && c.Status == "deleted"
	})
	if err := s.attachForge(ctx, all); err != nil {
		return nil, err
	}
	return all, nil
}

// copiesByKey indexes copies by "device/key", a shared one by each device's.
func copiesByKey(all []*Checkout) map[string]*Checkout {
	byKey := map[string]*Checkout{}
	for _, c := range all {
		byKey[c.DeviceID+"/"+c.Key] = c
		for _, a := range c.aliases {
			byKey[a] = c // another device's worktree of a shared copy
		}
	}
	return byKey
}

// mainIn is the main checkout of a linked worktree; c itself if it isn't one
// or its main checkout isn't known.
func (c *Checkout) mainIn(byKey map[string]*Checkout) *Checkout {
	if c.Kind == string(proto.KindLinkedWorktree) {
		if m := byKey[c.DeviceID+"/"+c.ParentKey]; m != nil {
			return m
		}
	}
	return c
}

// nest moves linked worktrees under their main checkout; returns top level.
func nest(all []*Checkout) []*Checkout {
	byKey := copiesByKey(all)
	var top []*Checkout
	for _, c := range all {
		if m := c.mainIn(byKey); m != c {
			m.Children = append(m.Children, c)
		} else {
			top = append(top, c)
		}
	}
	return top
}

type Repo struct {
	ID        int64
	Name      string      // shown name: the user's, else AutoName
	AutoName  string      // the first copy's name
	Slug      string      // URL: /repos/<Slug>
	Forge     []ForgeRepo // Phase 1
	Checkouts []*Checkout // every live checkout of this repo, across devices
	Others    []*copyRow  // what others share of it, for members in the organization view
	Org       bool        // the organization's, not personal
	Pulls     []*pullRow  // open ones the viewer wrote or is asked to review
	MorePulls int         // other open ones
	Issues    int         // open ones
	MyIssues  int         // those assigned to the viewer
	Severity  Severity
	Count     int

	CreatedAt  int64 // when the tracker first saw it
	ArchivedAt int64 // 0 = not archived
}

func (r *Repo) Archived() bool { return r.ArchivedAt != 0 }

// LastCommit is the newest commit the tracker knows of: any branch on any
// device, or the latest push to a forge. 0 = unknown.
func (r *Repo) LastCommit() int64 {
	var t int64
	for _, c := range r.Checkouts {
		for _, b := range c.Refs {
			t = max(t, b.CommittedAt)
		}
	}
	for _, f := range r.Forge {
		t = max(t, f.PushedAt)
	}
	return t
}

// LastActive is the latest local activity (edits, commits, checkouts) in
// any copy. 0 = none seen.
func (r *Repo) LastActive() int64 {
	var t int64
	for _, c := range r.Checkouts {
		t = max(t, c.LastAct)
	}
	for _, c := range r.Others {
		t = max(t, c.LastAct)
	}
	return t
}

// RepoSort is a way to order the dashboard.
type RepoSort struct{ Key, Label string }

// repoSorts lists the dashboard's orders; the first is the default.
var repoSorts = []RepoSort{
	{"commit", "Latest commit"},
	{"attention", "Needs attention"},
	{"active", "Recently worked on"},
	{"name", "Name (A–Z)"},
	{"added", "Recently added"},
	{"copies", "Most copies"},
}

func validSort(key string) bool {
	return slices.ContainsFunc(repoSorts, func(o RepoSort) bool { return o.Key == key })
}

// sortRepos orders repos by key (see repoSorts). Ties fall back to the
// worst-first order, then the name, so the list never shuffles.
func sortRepos(repos []*Repo, key string) {
	type keyed struct {
		r              *Repo
		commit, active int64
		name           string
	}
	ks := make([]keyed, len(repos))
	for i, r := range repos {
		ks[i] = keyed{r: r, commit: r.LastCommit(), active: r.LastActive(), name: strings.ToLower(r.Name)}
	}
	attention := func(a, b keyed) int {
		if c := cmp.Compare(b.r.Severity, a.r.Severity); c != 0 {
			return c
		}
		// Repos that exist on a device before forge-only ones.
		return cmp.Compare(b2i(b.r.Count > 0), b2i(a.r.Count > 0))
	}
	var primary func(a, b keyed) int
	switch key {
	case "commit":
		primary = func(a, b keyed) int { return cmp.Compare(b.commit, a.commit) }
	case "active":
		primary = func(a, b keyed) int { return cmp.Compare(b.active, a.active) }
	case "name":
		primary = func(a, b keyed) int { return 0 }
	case "added":
		primary = func(a, b keyed) int { return cmp.Compare(b.r.CreatedAt, a.r.CreatedAt) }
	case "copies":
		primary = func(a, b keyed) int { return cmp.Compare(b.r.Count, a.r.Count) }
	default:
		primary = attention
	}
	slices.SortStableFunc(ks, func(a, b keyed) int {
		if c := primary(a, b); c != 0 {
			return c
		}
		if key != "name" {
			if c := attention(a, b); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.name, b.name)
	})
	for i, k := range ks {
		repos[i] = k.r
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Callout is one checkout that has something to say, named by its device.
type Callout struct {
	Device   string
	Branch   string
	Worktree bool
	Path     string
	Other    bool // someone else's, which they share
	Severity Severity
	Badges   []Badge // only the ones worth reading: alert, warn, info
}

// Callouts lists the checkouts that need a look, worst first, so the
// dashboard can name the device instead of laying devices out as columns.
func (r *Repo) Callouts() []Callout {
	var out []Callout
	for _, c := range r.Checkouts {
		var bs []Badge
		for _, b := range c.Badges() {
			if b.Class == "alert" || b.Class == "warn" || b.Class == "info" {
				bs = append(bs, b)
			}
		}
		if len(bs) == 0 {
			continue
		}
		br := c.Branch
		if c.Snap.Head.Detached {
			br = "@" + shortOID(c.Snap.Head.OID)
		} else if br == "" {
			br = c.Name
		}
		out = append(out, Callout{Device: c.DeviceName, Branch: br, Worktree: c.Kind == "linked-worktree",
			Path: c.Path, Severity: c.Severity(), Badges: bs})
	}
	for _, c := range r.Others {
		sev := c.Severity()
		if sev == SevClean {
			continue
		}
		br := c.Branch
		if c.Detached {
			br = "@" + c.Head
		} else if br == "" {
			br = c.Name
		}
		out = append(out, Callout{Device: c.username + "/" + c.Device, Branch: br, Worktree: c.Worktree, Other: true,
			Severity: sev, Badges: slices.DeleteFunc(slices.Clone(c.Badges), func(b Badge) bool { return b.Class == "muted" })})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return out[i].Severity > out[j].Severity
		}
		return out[i].Device < out[j].Device
	})
	return out
}

// Computers are devices that hold a copy of a repo, once each: the viewer's
// own, or other people's.
type Computers struct {
	N     int
	Names string // one per line, with when a stale one was last seen
}

// Mine are the viewer's computers that hold this repo.
func (r *Repo) Mine(me int64) Computers { return r.computers(me, true) }

// Theirs are other people's computers that hold it, as far as the viewer may
// see: everyone's for admins, else those that share their copies.
func (r *Repo) Theirs(me int64) Computers { return r.computers(me, false) }

func (r *Repo) computers(me int64, mine bool) Computers {
	seen := map[string]bool{}
	var names []string
	add := func(prefix string, d Sharer) {
		if seen[d.DeviceID] {
			return
		}
		seen[d.DeviceID] = true
		n := prefix + d.Name
		if d.Stale() {
			n += " (last seen " + ago(d.Last) + ")"
		}
		names = append(names, n)
	}
	for _, c := range r.Checkouts {
		if (c.UserID == me) != mine {
			continue
		}
		for _, d := range append([]Sharer{{DeviceID: c.DeviceID, Name: c.DeviceName, Last: c.DeviceLast}}, c.SharedWith...) {
			add("", d)
		}
	}
	if !mine {
		for _, c := range r.Others {
			for _, d := range append([]Sharer{{DeviceID: c.device, Name: c.Device, Last: c.lastSeen}}, c.SharedWith...) {
				add(c.username+"/", d)
			}
		}
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	return Computers{N: len(names), Names: strings.Join(names, "\n")}
}

func (s *Server) loadRepos(ctx context.Context) ([]*Repo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, `+repoLabelSQL+`, name, slug, created_at, archived_at, org FROM repos ORDER BY 2 COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*Repo{}
	var repos []*Repo
	for rows.Next() {
		r := &Repo{}
		if err := rows.Scan(&r.ID, &r.Name, &r.AutoName, &r.Slug, &r.CreatedAt, &r.ArchivedAt, &r.Org); err != nil {
			rows.Close()
			return nil, err
		}
		byID[r.ID] = r
		repos = append(repos, r)
	}
	rows.Close()

	cos, err := s.loadCheckouts(ctx, 0, false)
	if err != nil {
		return nil, err
	}
	for _, c := range cos {
		if r := byID[c.RepoID]; r != nil {
			r.Checkouts = append(r.Checkouts, c)
			r.Severity = max(r.Severity, c.Severity())
			r.Count++
		}
	}
	// Admins' checkouts are everyone's already.
	me := viewer(ctx)
	orgView := me != nil && me.Team && !me.Personal
	if me.seesShared() {
		shared, err := s.sharedCopies(ctx, 0)
		if err != nil {
			return nil, err
		}
		for _, c := range shared {
			if r := byID[c.repoID]; r != nil && c.uid != me.ID {
				r.Others = append(r.Others, c)
				r.Severity = max(r.Severity, c.Severity())
				r.Count++
			}
		}
	}
	if err := s.attachForgeRepos(ctx, byID); err != nil {
		return nil, err
	}
	pulls, err := s.loadPulls(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range pulls {
		switch r := byID[p.RepoID]; {
		case r == nil:
		case p.ByMe || p.ForMe:
			r.Pulls = append(r.Pulls, p)
		default:
			r.MorePulls++
		}
	}
	issues, err := s.loadIssues(ctx)
	if err != nil {
		return nil, err
	}
	for _, i := range issues {
		if r := byID[i.RepoID]; r != nil {
			r.Issues++
			r.MyIssues += boolInt(i.ForMe)
		}
	}
	// Hide repos with nothing to show (e.g. all checkouts deleted, no forge).
	out := repos[:0]
	for _, r := range repos {
		show := r.Count > 0 || len(r.Forge) > 0
		if me != nil && me.Personal { // org-wide forge accounts list the organization's
			show = r.Count > 0 || slices.ContainsFunc(r.Forge, func(f ForgeRepo) bool { return f.own }) || len(r.Pulls) > 0 || r.Issues > 0
		}
		if show || orgView && r.Org {
			out = append(out, r)
		}
	}
	sortRepos(out, "attention")
	return out, nil
}

func (s *Server) repoByID(ctx context.Context, id int64) (*Repo, error) {
	r := &Repo{ID: id}
	err := s.DB.QueryRowContext(ctx, `SELECT `+repoLabelSQL+`, name, slug, created_at, archived_at, org FROM repos WHERE id = ?`, id).Scan(&r.Name, &r.AutoName, &r.Slug, &r.CreatedAt, &r.ArchivedAt, &r.Org)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := s.attachForgeRepos(ctx, map[int64]*Repo{id: r}); err != nil {
		return nil, err
	}
	return r, nil
}

func itoa(n int64) string { return fmt.Sprintf("%d", n) }
