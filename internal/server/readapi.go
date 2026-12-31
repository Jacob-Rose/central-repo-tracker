package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// What the pages show, as JSON for scripts and coding agents: projects,
// copies, attention items and recent activity. Like the debug API it is GET
// only, behind requireRead, and never writes. A viewer gets their own copies
// (admins, everyone's), not the ones other members share with them. See
// docs/debug-access.md.

type apiRepoRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type apiCheckout struct {
	ID     int64      `json:"id"`
	Repo   apiRepoRef `json:"repo"`
	Device string     `json:"device"`
	AlsoOn []string   `json:"also_on,omitempty"` // other devices using this same folder
	Kind   string     `json:"kind"`
	Name   string     `json:"name"`
	Path   string     `json:"path"`
	Status string     `json:"status"` // live|offline|deleted
	Landed bool       `json:"landed,omitempty"`
	Error  string     `json:"error,omitempty"`

	Branch    string            `json:"branch"`
	Detached  bool              `json:"detached,omitempty"`
	Head      string            `json:"head"`
	Upstream  *proto.Upstream   `json:"upstream,omitempty"`
	Base      *proto.BranchBase `json:"base,omitempty"`
	Forges    []apiForgeCompare `json:"forges,omitempty"`
	Operation string            `json:"operation,omitempty"`

	Dirty      bool              `json:"dirty"`
	DirtySince int64             `json:"dirty_since,omitempty"`
	Changes    proto.Counts      `json:"changes"`
	Files      []proto.FileEntry `json:"files,omitempty"`
	FilesCut   bool              `json:"files_truncated,omitempty"`
	Stashes    int               `json:"stashes"`

	Unpushed []apiUnpushed `json:"unpushed"`

	Agent        string `json:"agent,omitempty"`
	Active       bool   `json:"active"`
	LastActivity int64  `json:"last_activity"`

	// How far to trust all this: when it was reported, and whether the
	// device has been heard from lately.
	Privacy     string `json:"privacy"`
	ObservedAt  int64  `json:"observed_at"`
	DeviceSeen  int64  `json:"device_last_seen"`
	DeviceStale bool   `json:"device_stale"`

	c *Checkout
}

type apiForgeCompare struct {
	Forge   string `json:"forge"`
	Remote  string `json:"remote"`
	Branch  string `json:"branch"`
	Known   bool   `json:"known"` // false: not compared yet, the rest means nothing
	Missing bool   `json:"missing,omitempty"`
	InSync  bool   `json:"in_sync"`
	Ahead   int    `json:"ahead"`
	Behind  int    `json:"behind"`
}

// apiUnpushed is a branch with commits that are on no remote.
type apiUnpushed struct {
	Branch  string      `json:"branch"`
	Reason  string      `json:"reason"`            // ahead|never_pushed|upstream_gone
	Ahead   *int        `json:"ahead"`             // commits; null: not known
	Commits []apiCommit `json:"commits,omitempty"` // one project only
	oid     string
}

type apiCommit struct {
	OID     string `json:"oid"`
	At      int64  `json:"at"`
	Subject string `json:"subject,omitempty"` // from privacy "paths" up
}

type apiRepo struct {
	apiRepoRef
	DefaultBranch string         `json:"default_branch,omitempty"`
	Archived      bool           `json:"archived"`
	Remotes       []string       `json:"remotes"`
	Forges        []apiForgeRepo `json:"forges"`
	Devices       []string       `json:"devices"`
	Copies        int            `json:"copies"`
	DirtyCopies   int            `json:"dirty_copies"`
	UnpushedCopy  int            `json:"unpushed_copies"`
	ActiveCopies  int            `json:"active_copies"`
	OpenPulls     int            `json:"open_pulls"`
	OpenIssues    int            `json:"open_issues"`
	Attention     int            `json:"attention"`
	LastCommit    int64          `json:"last_commit"`
	LastActivity  int64          `json:"last_activity"`
}

type apiForgeRepo struct {
	Name          string `json:"name"` // host/owner/name
	URL           string `json:"url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Mirror        bool   `json:"mirror"`
	PushedAt      int64  `json:"pushed_at"`
}

type apiBranch struct {
	Device     string `json:"device"`
	CheckoutID int64  `json:"checkout_id"`
	proto.Branch
}

type apiSyncBranch struct {
	Branch  string        `json:"branch"`
	Default bool          `json:"default"`
	Remotes []apiSyncCell `json:"remotes"`
}

type apiSyncCell struct {
	Remote  string `json:"remote"`
	OID     string `json:"oid,omitempty"`
	Unknown bool   `json:"unknown,omitempty"`
	Missing bool   `json:"missing,omitempty"`
	Lead    bool   `json:"lead,omitempty"` // has everything the others have
	Ahead   int    `json:"ahead"`
	Behind  int    `json:"behind"`
}

type apiPull struct {
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	URL       string   `json:"url"`
	Author    string   `json:"author"`
	Head      string   `json:"head"`
	Base      string   `json:"base"`
	Draft     bool     `json:"draft"`
	Review    string   `json:"review,omitempty"`
	Reviewers []string `json:"reviewers,omitempty"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

type apiIssue struct {
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	URL       string   `json:"url"`
	Author    string   `json:"author"`
	Assignees []string `json:"assignees,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Milestone string   `json:"milestone,omitempty"`
	Comments  int      `json:"comments"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

type apiCI struct {
	Branch   string `json:"branch"`
	Workflow string `json:"workflow"`
	SHA      string `json:"sha"`
	Status   string `json:"status"`
	URL      string `json:"url"`
	At       int64  `json:"at"`
}

type apiAttention struct {
	ID         int64       `json:"id"`
	Rule       string      `json:"rule"`
	Severity   string      `json:"severity"`
	Title      string      `json:"title"`
	Detail     string      `json:"detail,omitempty"`
	Hint       string      `json:"hint,omitempty"`
	Subject    string      `json:"subject"`
	Repo       *apiRepoRef `json:"repo"`
	FirstSeen  int64       `json:"first_seen"`
	LastSeen   int64       `json:"last_seen"`
	ResolvedAt int64       `json:"resolved_at,omitempty"`
	Dismissed  bool        `json:"dismissed,omitempty"`
}

type apiEvent struct {
	At         int64       `json:"at"`
	Repo       *apiRepoRef `json:"repo"`
	Device     string      `json:"device"`
	CheckoutID int64       `json:"checkout_id"`
	Name       string      `json:"name"`
	Branch     string      `json:"branch"` // the copy's current one
	Summary    string      `json:"summary"`
}

const (
	apiCommitsMax   = 50 // per unpushed branch
	apiRowsDefault  = 500
	apiRowsMax      = 5000
	apiActivityBack = 24 * time.Hour
)

// --- query parameters ---

// apiQuery reads parameters and keeps the first thing wrong with them. A
// misspelled filter is an error: left out, its answer would look like one to
// the question that was asked.
type apiQuery struct {
	v   url.Values
	err string
}

func newAPIQuery(r *http.Request, allowed ...string) *apiQuery {
	q := &apiQuery{v: r.URL.Query()}
	for k := range q.v {
		if !slices.Contains(allowed, k) {
			q.fail("unknown parameter %q; this endpoint takes: %s", k, cmp.Or(strings.Join(allowed, ", "), "none"))
		}
	}
	return q
}

func (q *apiQuery) fail(f string, a ...any) {
	if q.err == "" {
		q.err = fmt.Sprintf(f, a...)
	}
}

// flag is nil when the parameter isn't given.
func (q *apiQuery) flag(k string) *bool {
	if !q.v.Has(k) {
		return nil
	}
	b, err := strconv.ParseBool(q.v.Get(k))
	if err != nil {
		q.fail("%s must be 1 or 0", k)
		return nil
	}
	return &b
}

func (q *apiQuery) on(k string) bool { b := q.flag(k); return b != nil && *b }

func (q *apiQuery) limit() int {
	if !q.v.Has("limit") {
		return apiRowsDefault
	}
	n, err := strconv.Atoi(q.v.Get("limit"))
	if err != nil || n < 1 {
		q.fail("limit must be a positive number")
		return apiRowsDefault
	}
	return min(n, apiRowsMax)
}

// since takes unix seconds, or how long ago: 90m, 24h, 7d.
func (q *apiQuery) since(def time.Duration) int64 {
	v := q.v.Get("since")
	if !q.v.Has("since") {
		return time.Now().Add(-def).Unix()
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
		return n
	}
	if d, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n >= 0 && n <= 36500 {
			return time.Now().AddDate(0, 0, -n).Unix()
		}
	} else if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return time.Now().Add(-d).Unix()
	}
	q.fail("since must be unix seconds, or an age like 90m, 24h or 7d")
	return 0
}

// apiRepoID resolves a project's id or slug; 0 (and a 404) if the viewer has none such.
func (s *Server) apiRepoID(w http.ResponseWriter, r *http.Request, ref string) int64 {
	id, _, err := s.resolveRepoRef(r.Context(), ref)
	if err != nil {
		s.apiFail(w, err)
		return 0
	}
	if id == 0 || !s.repoVisible(r.Context(), id) {
		httpError(w, http.StatusNotFound, "no such repo")
		return 0
	}
	return id
}

// apiDevices are the ids of the viewer's devices with this name or id.
func (s *Server) apiDevices(w http.ResponseWriter, r *http.Request, ref string) (map[string]bool, bool) {
	devs, err := s.loadDevices(r.Context(), false)
	if err != nil {
		s.apiFail(w, err)
		return nil, false
	}
	ids := map[string]bool{}
	for _, d := range devs {
		if d.ID == ref || strings.EqualFold(d.Name, ref) {
			ids[d.ID] = true
		}
	}
	if len(ids) == 0 {
		httpError(w, http.StatusNotFound, "no such device")
		return nil, false
	}
	return ids, true
}

// reposAtRemote are the projects with a remote at this git URL, under any of
// the names its server goes by.
func (s *Server) reposAtRemote(ctx context.Context, raw string, cos []*Checkout) (map[int64]bool, error) {
	ix, err := loadRemoteIndex(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	key, f := ix.Resolve(gitx.NormalizeRemote(raw, nil))
	out := map[int64]bool{}
	if f != nil && f.repoID != 0 {
		out[f.repoID] = true
	}
	for _, c := range cos {
		for _, k := range c.remoteKey {
			if k == key {
				out[c.RepoID] = true
			}
		}
	}
	return out, nil
}

func (q *apiQuery) remote() string {
	v := q.v.Get("remote")
	if q.v.Has("remote") && gitx.NormalizeRemote(v, nil) == "" {
		q.fail("remote must be a git URL, e.g. git@github.com:me/app.git")
	}
	return v
}

// --- copies ---

// unpushedBranch says whether a branch has commits on no remote, as far as
// its device knows. merged has the tips pull requests were merged at: a
// squashed branch isn't on a remote anymore, but its work is.
func unpushedBranch(b proto.Branch, merged map[string]bool) (apiUnpushed, bool) {
	u := apiUnpushed{Branch: b.Name, oid: b.OID}
	if merged[b.OID] {
		return u, false
	}
	// Commits that reached the default branch are on a remote, whatever the
	// branch's own upstream has.
	if b.Base != nil && b.Base.Ahead == 0 {
		return u, false
	}
	if b.Upstream != "" && !b.UpstreamGone {
		u.Reason, u.Ahead = "ahead", &b.Ahead
		if b.Base != nil {
			u.Ahead = new(int)
			*u.Ahead = min(b.Ahead, b.Base.Ahead)
		}
		return u, b.Ahead > 0
	}
	for _, on := range b.OnRemotes { // pushed without setting an upstream
		if u.Ahead == nil || on.Ahead < *u.Ahead {
			u.Reason, u.Ahead = "ahead", &on.Ahead
		}
	}
	if u.Ahead != nil {
		return u, *u.Ahead > 0
	}
	u.Reason = "never_pushed"
	if b.UpstreamGone {
		u.Reason = "upstream_gone"
	}
	if b.Base != nil {
		u.Ahead = &b.Base.Ahead
	}
	return u, true
}

// currentBranch is the copy's branch as its own snapshot has it, which can be
// newer than its repo's refs.
func (c *Checkout) currentBranch(refs []proto.Branch) (proto.Branch, bool) {
	h := c.Snap.Head
	if h.Detached || h.Unborn || h.Branch == "" {
		return proto.Branch{}, false
	}
	b := proto.Branch{Name: h.Branch, Base: c.Base}
	if i := slices.IndexFunc(refs, func(b proto.Branch) bool { return b.Name == h.Branch }); i >= 0 {
		b = refs[i]
	}
	b.OID = h.OID
	if u := c.Snap.Upstream; u != nil {
		b.Upstream, b.Ahead, b.Behind, b.UpstreamGone = u.Ref, u.Ahead, u.Behind, u.Gone
	}
	return b, true
}

// apiCheckouts turns loaded copies into rows. all has to hold each one's main
// checkout and worktrees: a branch counts for the copy that has it checked
// out, and the others for the main checkout.
func (s *Server) apiCheckouts(ctx context.Context, all []*Checkout) ([]*apiCheckout, error) {
	names, err := s.repoLabels(ctx)
	if err != nil {
		return nil, err
	}
	merged := map[int64]map[string]bool{}
	mains := copiesByKey(all)
	elsewhere := map[*Checkout]map[string]bool{} // main → branches its worktrees have
	for _, c := range all {
		if merged[c.RepoID] == nil {
			ms, err := s.repoMerges(ctx, c.RepoID)
			if err != nil {
				return nil, err
			}
			merged[c.RepoID] = map[string]bool{}
			for _, m := range ms {
				merged[c.RepoID][m.HeadOID] = true
			}
		}
		if m := c.mainIn(mains); m != c && c.Status != "deleted" {
			if elsewhere[m] == nil {
				elsewhere[m] = map[string]bool{}
			}
			elsewhere[m][c.Snap.Head.Branch] = true
		}
	}
	out := make([]*apiCheckout, 0, len(all))
	for _, c := range all {
		sn := &c.Snap
		_, seen := c.lastSeenOn()
		a := &apiCheckout{c: c, ID: c.ID, Repo: refOf(names, c.RepoID), Device: c.DeviceName, Kind: c.Kind, Name: c.Name, Path: c.Path,
			Status: c.Status, Landed: c.Landed, Error: sn.Error,
			Branch: c.Branch, Detached: sn.Head.Detached, Head: sn.Head.OID, Upstream: sn.Upstream, Base: c.Base, Operation: sn.Op,
			Dirty: sn.Counts.Dirty(), DirtySince: c.DirtySince, Changes: sn.Counts, Files: sn.Files, FilesCut: sn.Truncated,
			Unpushed: []apiUnpushed{},
			Agent:    c.AgentTool, Active: c.Status == "live" && c.LastAct >= time.Now().Add(-agentActiveFor).Unix(), LastActivity: c.LastAct,
			Privacy: sn.Privacy.String(), ObservedAt: c.ObservedAt, DeviceSeen: seen, DeviceStale: c.DeviceStale()}
		if a.Error == "" && sn.Worktree != nil && sn.Worktree.Missing {
			a.Error = "worktree directory is gone"
		}
		for _, d := range c.SharedWith {
			a.AlsoOn = append(a.AlsoOn, d.Name)
		}
		if sn.Stash != nil {
			a.Stashes = sn.Stash.Count
		}
		for _, f := range c.Forge {
			a.Forges = append(a.Forges, apiForgeCompare{Forge: f.Forge, Remote: f.Remote, Branch: f.Branch, Known: f.Known,
				Missing: f.Missing, InSync: f.InSync, Ahead: f.LocalAhead, Behind: f.LocalBehind})
		}
		m := c.mainIn(mains)
		add := func(b proto.Branch) {
			if u, ok := unpushedBranch(b, merged[c.RepoID]); ok {
				a.Unpushed = append(a.Unpushed, u)
			}
		}
		// What a removed worktree had that landed isn't waiting to be pushed.
		if cur, ok := c.currentBranch(m.Refs); ok && !c.Landed {
			add(cur)
		}
		if m == c {
			for _, b := range c.Refs {
				if (b.Name != sn.Head.Branch || sn.Head.Detached) && !elsewhere[c][b.Name] {
					add(b)
				}
			}
		}
		out = append(out, a)
	}
	return out, nil
}

func refOf(names map[int64]repoLabel, id int64) apiRepoRef {
	return apiRepoRef{ID: id, Name: names[id].Name, Slug: names[id].Slug}
}

// apiCopies loads the viewer's copies as rows, of one project or (0) all.
func (s *Server) apiCopies(ctx context.Context, repoID int64, deleted bool) ([]*Checkout, []*apiCheckout, error) {
	cos, err := s.loadCheckouts(ctx, repoID, deleted)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.apiCheckouts(ctx, cos)
	return cos, rows, err
}

func (s *Server) apiCheckoutList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := newAPIQuery(r, "repo", "remote", "device", "dirty", "unpushed", "agent", "active", "deleted", "files")
	dirty, unpushed, active, deleted, files := q.flag("dirty"), q.flag("unpushed"), q.flag("active"), q.on("deleted"), q.on("files")
	remote, agent := q.remote(), q.v.Get("agent")
	if q.err != "" {
		httpError(w, http.StatusBadRequest, q.err)
		return
	}
	var repoID int64
	if q.v.Has("repo") {
		if repoID = s.apiRepoID(w, r, q.v.Get("repo")); repoID == 0 {
			return
		}
	}
	var devs map[string]bool
	if q.v.Has("device") {
		var ok bool
		if devs, ok = s.apiDevices(w, r, q.v.Get("device")); !ok {
			return
		}
	}
	cos, rows, err := s.apiCopies(ctx, repoID, deleted)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	var at map[int64]bool
	if remote != "" {
		if at, err = s.reposAtRemote(ctx, remote, cos); err != nil {
			s.apiFail(w, err)
			return
		}
	}
	rows = slices.DeleteFunc(rows, func(a *apiCheckout) bool {
		on := devs == nil || devs[a.c.DeviceID] || slices.ContainsFunc(a.c.SharedWith, func(d Sharer) bool { return devs[d.DeviceID] })
		return !on || at != nil && !at[a.c.RepoID] ||
			dirty != nil && a.Dirty != *dirty || unpushed != nil && (len(a.Unpushed) > 0) != *unpushed ||
			active != nil && a.Active != *active ||
			agent == "any" && a.Agent == "" || agent != "" && agent != "any" && !strings.EqualFold(a.Agent, agent)
	})
	if !files {
		for _, a := range rows {
			a.Files, a.FilesCut = nil, false
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"now": time.Now().Unix(), "checkouts": rows})
}

// --- projects ---

// apiRepoRow sums a project up from its copies.
func (s *Server) apiRepoRow(ctx context.Context, rp *Repo, copies []*apiCheckout, attention int) *apiRepo {
	o := &apiRepo{apiRepoRef: apiRepoRef{rp.ID, rp.Name, rp.Slug}, DefaultBranch: s.mainBranch(ctx, rp.ID, rp.Checkouts),
		Archived: rp.Archived(), Remotes: []string{}, Forges: []apiForgeRepo{}, Devices: []string{},
		OpenPulls: len(rp.Pulls) + rp.MorePulls, OpenIssues: rp.Issues, Attention: attention, LastCommit: rp.LastCommit()}
	for _, f := range rp.Forge {
		o.Forges = append(o.Forges, apiForgeRepo{Name: f.Host + "/" + f.FullName, URL: f.URL, DefaultBranch: f.DefaultBranch,
			Private: f.Private, Mirror: f.Mirror, PushedAt: f.PushedAt})
	}
	for _, a := range copies {
		if a.Status == "deleted" {
			continue
		}
		o.Copies++
		o.DirtyCopies += b2i(a.Dirty)
		o.UnpushedCopy += b2i(len(a.Unpushed) > 0)
		o.ActiveCopies += b2i(a.Active)
		o.LastActivity = max(o.LastActivity, a.LastActivity)
		o.Devices = append(append(o.Devices, a.Device), a.AlsoOn...)
		for _, l := range a.c.remoteLabel {
			o.Remotes = append(o.Remotes, l)
		}
	}
	slices.Sort(o.Devices)
	slices.Sort(o.Remotes)
	o.Devices, o.Remotes = slices.Compact(o.Devices), slices.Compact(o.Remotes)
	return o
}

// attentionCounts is the open, undismissed items per project.
func (s *Server) attentionCounts(ctx context.Context) (map[int64]int, error) {
	own, args := scope(ctx, ownAttention)
	rows, err := s.DB.QueryContext(ctx, `SELECT a.repo_id, COUNT(*) FROM attention_items a
		WHERE a.resolved_at IS NULL AND a.dismissed = 0 AND a.repo_id IS NOT NULL`+own+` GROUP BY a.repo_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (s *Server) apiRepoList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := newAPIQuery(r, "q", "remote", "archived")
	remote, archived, find := q.remote(), q.on("archived"), strings.ToLower(strings.TrimSpace(q.v.Get("q")))
	if q.err != "" {
		httpError(w, http.StatusBadRequest, q.err)
		return
	}
	repos, err := s.loadRepos(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	cos, copies, err := s.apiCopies(ctx, 0, false)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	attention, err := s.attentionCounts(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	var at map[int64]bool
	if remote != "" {
		if at, err = s.reposAtRemote(ctx, remote, cos); err != nil {
			s.apiFail(w, err)
			return
		}
	}
	byRepo := map[int64][]*apiCheckout{}
	for _, a := range copies {
		byRepo[a.c.RepoID] = append(byRepo[a.c.RepoID], a)
	}
	out := []*apiRepo{}
	for _, rp := range repos {
		// Asked for by its URL, an archived project is still the answer.
		if at != nil && !at[rp.ID] || at == nil && rp.Archived() && !archived || !strings.Contains(strings.ToLower(rp.Name), find) {
			continue
		}
		out = append(out, s.apiRepoRow(ctx, rp, byRepo[rp.ID], attention[rp.ID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"now": time.Now().Unix(), "repos": out})
}

func (s *Server) apiRepoDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := newAPIQuery(r, "deleted")
	deleted := q.on("deleted")
	if q.err != "" {
		httpError(w, http.StatusBadRequest, q.err)
		return
	}
	id := s.apiRepoID(w, r, r.PathValue("id"))
	if id == 0 {
		return
	}
	fail := func(err error) bool {
		if err != nil {
			s.apiFail(w, err)
		}
		return err != nil
	}
	rp, err := s.repoByID(ctx, id)
	if fail(err) {
		return
	}
	if rp == nil {
		httpError(w, http.StatusNotFound, "no such repo")
		return
	}
	cos, copies, err := s.apiCopies(ctx, id, deleted)
	if fail(err) || fail(s.addUnpushedCommits(ctx, id, cos, copies)) {
		return
	}
	pulls, err := s.loadPulls(ctx)
	if fail(err) {
		return
	}
	issues, err := s.loadIssues(ctx)
	if fail(err) {
		return
	}
	attention, err := s.loadAttention(ctx, id, false, false, apiRowsMax)
	if fail(err) {
		return
	}
	ci, err := s.repoCI(ctx, id)
	if fail(err) {
		return
	}
	ix, err := loadRemoteIndex(ctx, s.DB)
	if fail(err) {
		return
	}

	ps, is, runs := []apiPull{}, []apiIssue{}, []apiCI{}
	for _, p := range pulls {
		if p.RepoID == id {
			ps = append(ps, apiPull{p.Number, p.Title, p.URL, p.Author, p.Head, p.Base, p.Draft, p.Review, p.Reviewers, p.CreatedAt, p.UpdatedAt})
		}
	}
	for _, i := range issues {
		if i.RepoID == id {
			is = append(is, apiIssue{i.Number, i.Title, i.URL, i.Author, i.Assignees, i.Labels, i.Milestone, i.Comments, i.CreatedAt, i.UpdatedAt})
		}
	}
	for _, c := range ci {
		runs = append(runs, apiCI{c.Branch, c.Workflow, c.SHA, c.Status, c.URL, c.At})
	}
	branches, diverged := []apiBranch{}, []apiSyncBranch{}
	var live []*Checkout
	for _, c := range cos {
		if c.Status == "deleted" {
			continue
		}
		live = append(live, c)
		for _, b := range c.Refs {
			branches = append(branches, apiBranch{c.DeviceName, c.ID, b})
		}
	}
	if rs := s.remoteSync(ctx, ix, id, live); rs != nil {
		for _, b := range rs.OutOfSync() {
			o := apiSyncBranch{Branch: b.Name, Default: b.Default}
			for i, c := range b.Cells {
				o.Remotes = append(o.Remotes, apiSyncCell{rs.Remotes[i].Label, c.OID, c.Unknown, c.Missing, c.Lead, c.Ahead, c.Behind})
			}
			diverged = append(diverged, o)
		}
	}
	rp.Checkouts, rp.MorePulls, rp.Issues = live, len(ps), len(is)
	open := 0
	for _, a := range attention {
		open += b2i(!a.Dismissed)
	}
	writeJSON(w, http.StatusOK, map[string]any{"now": time.Now().Unix(), "repo": s.apiRepoRow(ctx, rp, copies, open),
		"checkouts": copies, "branches": branches, "remotes_out_of_sync": diverged,
		"pulls": ps, "issues": is, "attention": attention, "ci": runs})
}

// addUnpushedCommits lists the commits of each unpushed branch, from the
// commit graphs the devices sent: those no remote's branches lead to.
func (s *Server) addUnpushedCommits(ctx context.Context, repoID int64, cos []*Checkout, copies []*apiCheckout) error {
	own, args := scope(ctx, ownDevice)
	rows, err := s.DB.QueryContext(ctx, `SELECT r.graph FROM repo_refs r
		JOIN checkouts c ON c.device_id = r.device_id AND c.key = r.checkout_key
		JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL
		WHERE c.repo_id = ?`+own, append([]any{repoID}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	commits := map[string]proto.GraphCommit{}
	for rows.Next() {
		var js string
		if err := rows.Scan(&js); err != nil {
			return err
		}
		var g []proto.GraphCommit
		_ = json.Unmarshal([]byte(js), &g)
		for _, c := range g {
			if commits[c.OID].Subject == "" { // copies differ in what they tell
				commits[c.OID] = c
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var tips []string
	for _, c := range cos {
		for _, rm := range c.Remotes {
			for _, oid := range rm.Heads {
				tips = append(tips, oid)
			}
		}
	}
	walk := func(from []string, skip map[string]bool) map[string]bool {
		seen := map[string]bool{}
		for stack := slices.Clone(from); len(stack) > 0; {
			oid := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if c, ok := commits[oid]; ok && !seen[oid] && !skip[oid] {
				seen[oid] = true
				stack = append(stack, c.Parents...)
			}
		}
		return seen
	}
	pushed := walk(tips, nil)
	for _, a := range copies {
		for i := range a.Unpushed {
			u := &a.Unpushed[i]
			for oid := range walk([]string{u.oid}, pushed) {
				u.Commits = append(u.Commits, apiCommit{oid, commits[oid].At, commits[oid].Subject})
			}
			slices.SortFunc(u.Commits, func(a, b apiCommit) int {
				return cmp.Or(cmp.Compare(b.At, a.At), cmp.Compare(a.OID, b.OID))
			})
			// A graph is cut off at its old end, where a remote's tip may
			// be out of sight: never more than there are known to be.
			n := apiCommitsMax
			if u.Ahead != nil {
				n = min(n, *u.Ahead)
			}
			u.Commits = u.Commits[:min(n, len(u.Commits))]
		}
	}
	return nil
}

// --- attention ---

// loadAttention lists the viewer's attention items, open ones worst first,
// then resolved ones. repoID 0: of every project.
func (s *Server) loadAttention(ctx context.Context, repoID int64, resolved, dismissed bool, limit int) ([]apiAttention, error) {
	names, err := s.repoLabels(ctx)
	if err != nil {
		return nil, err
	}
	own, args := scope(ctx, ownAttention)
	q := `SELECT a.id, a.rule, a.severity, a.title, a.detail, a.hint, a.subject, COALESCE(a.repo_id, 0), a.first_seen, a.last_seen,
			COALESCE(a.resolved_at, 0), a.dismissed
		FROM attention_items a WHERE ? IN (0, a.repo_id)` + own
	args = append([]any{repoID}, args...)
	if !resolved {
		q += ` AND a.resolved_at IS NULL`
	}
	if !dismissed {
		q += ` AND a.dismissed = 0`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY a.resolved_at IS NOT NULL, a.resolved_at DESC,
		CASE a.severity WHEN 'alert' THEN 0 WHEN 'warn' THEN 1 ELSE 2 END, a.first_seen, a.id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []apiAttention{}
	for rows.Next() {
		var a apiAttention
		var repo int64
		if err := rows.Scan(&a.ID, &a.Rule, &a.Severity, &a.Title, &a.Detail, &a.Hint, &a.Subject, &repo, &a.FirstSeen, &a.LastSeen,
			&a.ResolvedAt, &a.Dismissed); err != nil {
			return nil, err
		}
		if _, ok := names[repo]; ok {
			ref := refOf(names, repo)
			a.Repo = &ref
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Server) apiAttentionList(w http.ResponseWriter, r *http.Request) {
	q := newAPIQuery(r, "repo", "resolved", "dismissed", "limit")
	resolved, dismissed, limit := q.on("resolved"), q.on("dismissed"), q.limit()
	if q.err != "" {
		httpError(w, http.StatusBadRequest, q.err)
		return
	}
	var repoID int64
	if q.v.Has("repo") {
		if repoID = s.apiRepoID(w, r, q.v.Get("repo")); repoID == 0 {
			return
		}
	}
	items, err := s.loadAttention(r.Context(), repoID, resolved, dismissed, limit+1)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	more := len(items) > limit
	writeJSON(w, http.StatusOK, map[string]any{"now": time.Now().Unix(), "attention": items[:min(limit, len(items))], "more": more})
}

// --- activity ---

func (s *Server) apiActivity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := newAPIQuery(r, "since", "repo", "device", "limit")
	since, limit := q.since(apiActivityBack), q.limit()
	if q.err != "" {
		httpError(w, http.StatusBadRequest, q.err)
		return
	}
	var repoID int64
	if q.v.Has("repo") {
		if repoID = s.apiRepoID(w, r, q.v.Get("repo")); repoID == 0 {
			return
		}
	}
	own, ownArgs := scope(ctx, ownDevice)
	where, args := ` WHERE e.at >= ? AND ? IN (0, c.repo_id)`+own, append([]any{labelViewer(ctx), since, repoID}, ownArgs...)
	if q.v.Has("device") {
		devs, ok := s.apiDevices(w, r, q.v.Get("device"))
		if !ok {
			return
		}
		where += ` AND d.id IN (?` + strings.Repeat(", ?", len(devs)-1) + `)`
		for id := range devs {
			args = append(args, id)
		}
	}
	names, err := s.repoLabels(ctx)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT e.at, COALESCE(c.repo_id, 0), `+deviceLabelSQL+`, c.id, c.name, c.branch, e.summary
		FROM checkout_events e JOIN checkouts c ON c.id = e.checkout_id JOIN devices d ON d.id = c.device_id
		LEFT JOIN users u ON u.id = d.user_id`+where+` ORDER BY e.at DESC, e.id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	defer rows.Close()
	events := []apiEvent{}
	for rows.Next() {
		var e apiEvent
		var repo int64
		if err := rows.Scan(&e.At, &repo, &e.Device, &e.CheckoutID, &e.Name, &e.Branch, &e.Summary); err != nil {
			s.apiFail(w, err)
			return
		}
		if _, ok := names[repo]; ok {
			ref := refOf(names, repo)
			e.Repo = &ref
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		s.apiFail(w, err)
		return
	}
	more := len(events) > limit
	writeJSON(w, http.StatusOK, map[string]any{"now": time.Now().Unix(), "since": since, "events": events[:min(limit, len(events))], "more": more})
}
