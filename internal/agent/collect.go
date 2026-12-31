package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// MaxFiles caps the file list in a snapshot; counts stay exact.
const MaxFiles = 500

// maxStat caps how many dirty files are stat'ed for ages per collection.
const maxStat = 2000

// Collector builds snapshots for checkouts.
type Collector struct {
	Store     *Store
	Privacy   Privacy
	Overrides map[string]proto.PrivacyLevel
	Resolve   gitx.HostResolver
	HidePaths bool
	Now       func() time.Time
	// LocalView collects full detail (file names and line stats) for the
	// local UI, which never leaves this machine. Repos with privacy off
	// stay skipped.
	LocalView bool

	// mainKeys maps a main worktree path to its checkout key, so linked
	// worktrees can reference their parent.
	mu       sync.Mutex
	mainKeys map[string]string
	// history caches each checkout's history fingerprints by HEAD OID: the
	// walk is the costliest part of a collection and only changes with HEAD.
	history map[string]historyAt
	bases   map[string]baseCache // branch points by checkout key
	indexes *indexCopies         // set by the daemon; nil = always read the repo's own index
}

type historyAt struct {
	oid string
	h   *proto.History
}

func NewCollector(st *Store) (*Collector, error) {
	ov, err := st.Overrides()
	if err != nil {
		return nil, err
	}
	c := &Collector{
		Store:     st,
		Privacy:   Privacy{Deny: append(append([]string{}, DefaultDeny...), splitList(st.Get("deny_extra"))...)},
		Overrides: ov,
		Resolve:   gitx.SSHConfigResolver(),
		HidePaths: st.Get("hide_paths") == "1",
		Now:       time.Now,
		mainKeys:  map[string]string{},
		history:   map[string]historyAt{},
		bases:     map[string]baseCache{},
	}
	if k := st.Get("path_hash_key"); k != "" {
		c.Privacy.HashKey = []byte(k)
	}
	return c, nil
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// Result of collecting one checkout.
type Result struct {
	Key      string
	Snapshot *proto.Snapshot // nil when privacy is off
	Hash     string
	Changed  bool // hash differs from last sent
	Refs     *proto.RepoRefs
	Level    proto.PrivacyLevel
	Withdraw bool // privacy is off now, but the server has a snapshot
}

// Collect builds the snapshot for one discovered checkout. Linked worktrees
// must be collected after their main checkout (Discover orders them so).
func (c *Collector) Collect(ctx context.Context, f Found) (*Result, error) {
	row, err := c.Store.CheckoutFor(Locator(f.Path, f.Root), f.Path)
	if err != nil {
		return nil, err
	}
	if f.Kind == proto.KindMain {
		c.mu.Lock()
		c.mainKeys[f.Path] = row.Key
		c.mu.Unlock()
	}
	level := LevelFor(f.Path, f.Root, c.Overrides)
	if c.LocalView && level != proto.PrivacyOff {
		level = proto.PrivacyStats
	}
	rf := ReadRepoFile(f.Path)
	if rf != nil && rf.Privacy != nil && *rf.Privacy < level && (!c.LocalView || *rf.Privacy == proto.PrivacyOff) {
		level = *rf.Privacy
	}
	res := &Result{Key: row.Key, Level: level}
	if level == proto.PrivacyOff {
		// Turned off after it was reported: take it off the server too.
		res.Withdraw = row.LastHash != ""
		return res, nil
	}

	now := c.Now().Unix()
	snap := &proto.Snapshot{
		Schema:      proto.SchemaVersion,
		CheckoutKey: row.Key,
		Kind:        f.Kind,
		Privacy:     level,
		Name:        filepath.Base(f.Path),
		DisplayPath: c.displayPath(f.Path),
		SharedKey:   sharedKey(f.Path),
		ObservedAt:  now,
	}
	if rf != nil && rf.Name != "" && f.Kind == proto.KindMain {
		snap.Name = rf.Name
	}
	if f.Kind == proto.KindLinkedWorktree {
		snap.ParentKey = c.parentKey(f.MainPath)
		snap.Worktree = &proto.Worktree{
			Locked: f.Locked, Prunable: f.Prunable, Missing: f.Missing,
			Ephemeral: isTemp(f.Path),
		}
	}

	if f.Missing {
		// The directory is gone; report the last known state with Missing set,
		// so lost work in a deleted agent worktree still raises an alert.
		if row.LastSnapshot != "" {
			var last proto.Snapshot
			if json.Unmarshal([]byte(row.LastSnapshot), &last) == nil {
				last.Worktree = snap.Worktree
				last.ObservedAt = now
				snap = &last
			}
		}
		return c.finish(res, row, snap)
	}

	if err := c.fill(ctx, f, row, snap); err != nil {
		snap.Error = err.Error()
	}
	if f.Kind == proto.KindMain {
		if refs, err := c.repoRefs(ctx, f.Path, row.Key, now, level); err == nil {
			res.Refs = refs
		}
	}
	return c.finish(res, row, snap)
}

func (c *Collector) finish(res *Result, row *CheckoutRow, snap *proto.Snapshot) (*Result, error) {
	h, err := snap.StateHash()
	if err != nil {
		return nil, err
	}
	res.Snapshot, res.Hash, res.Changed = snap, h, h != row.LastHash
	return res, nil
}

func (c *Collector) parentKey(mainPath string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, ok := c.mainKeys[mainPath]; ok {
		return k
	}
	// Main not collected in this pass: look it up by any locator with this path.
	rows, err := c.Store.Checkouts()
	if err == nil {
		for _, r := range rows {
			if r.Path == mainPath {
				c.mainKeys[mainPath] = r.Key
				return r.Key
			}
		}
	}
	return ""
}

func (c *Collector) fill(ctx context.Context, f Found, row *CheckoutRow, snap *proto.Snapshot) error {
	dirs, err := gitx.ResolveDirs(ctx, f.Path)
	if err != nil {
		return err
	}
	st, err := c.indexes.status(ctx, f.Path, dirs.GitDir)
	if err != nil {
		return err
	}

	snap.Head = proto.Head{Branch: st.Branch, OID: st.OID, Detached: st.Detached, Unborn: st.Unborn}
	snap.Op = gitx.Op(dirs.GitDir)
	if snap.Op == "rebase" {
		snap.OpBranch = gitx.OpBranch(dirs.GitDir)
	}

	// Remotes and upstream.
	remotes, _ := gitx.ListRemotes(ctx, f.Path)
	for _, r := range remotes {
		if u := gitx.NormalizeRemote(r.URL, c.Resolve); u != "" {
			snap.RepoHints.Remotes = append(snap.RepoHints.Remotes, proto.Remote{Name: r.Name, URL: u})
		}
	}
	if st.Upstream != "" {
		up := &proto.Upstream{Ref: st.Upstream, Ahead: st.Ahead, Behind: st.Behind, Gone: !st.HasAB}
		up.Remote, up.Branch = splitUpstream(st.Upstream, remotes)
		if refs, err := gitx.ListRefs(ctx, f.Path); err == nil {
			for _, r := range refs {
				if r.Name == "refs/remotes/"+st.Upstream {
					up.OID = r.OID
				}
			}
		}
		snap.Upstream = up
	}

	// Root commits never change for a history; compute once.
	roots := row.RootCommits
	if len(roots) == 0 && !st.Unborn {
		if roots, err = gitx.RootCommits(ctx, f.Path); err == nil && len(roots) > 0 {
			_ = c.Store.SetRootCommits(row.Key, roots)
		}
	}
	snap.RepoHints.RootCommits = roots
	if !st.Unborn && st.OID != "" {
		snap.RepoHints.History = c.historyFor(ctx, f.Path, row, st.OID)
	}

	// Stash is shared by all worktrees of a repo: report it on the main only.
	if f.Kind == proto.KindMain && st.StashEntries > 0 {
		stash := &proto.Stash{Count: st.StashEntries}
		if ts, err := gitx.StashTimes(ctx, f.Path); err == nil && len(ts) > 0 {
			stash.OldestAt = ts[len(ts)-1]
		}
		snap.Stash = stash
	}

	if snap.Worktree != nil {
		if fi, err := os.Stat(filepath.Join(dirs.GitDir, "gitdir")); err == nil {
			snap.Worktree.CreatedAt = fi.ModTime().Unix()
		}
		snap.Worktree.Name = dirs.WorktreeName()
	}

	// Files, counts, dirty ages.
	var dirtyPaths []string
	var files []proto.FileEntry
	var stats map[string][2]int
	if snap.Privacy >= proto.PrivacyStats {
		stats = numstats(ctx, f.Path)
	}
	for _, e := range st.Entries {
		if e.Kind == gitx.EntryIgnored {
			continue
		}
		dirtyPaths = append(dirtyPaths, e.Path)
		if c.Privacy.Denied(e.Path) {
			snap.Counts.Redacted++
			continue
		}
		switch {
		case e.Conflicted():
			snap.Counts.Conflicted++
		case e.Untracked():
			snap.Counts.Untracked++
		default:
			if e.Staged() {
				snap.Counts.Staged++
			}
			if e.Unstaged() {
				snap.Counts.Unstaged++
			}
		}
		if snap.Privacy >= proto.PrivacyPaths {
			if len(files) >= MaxFiles {
				snap.Truncated = true
				continue
			}
			fe := proto.FileEntry{Path: c.Privacy.MaskPath(e.Path), XY: e.XY}
			if s, ok := stats[e.Path]; ok && s[0] >= 0 {
				a, d := s[0], s[1]
				fe.Added, fe.Deleted = &a, &d
			}
			files = append(files, fe)
		}
	}
	snap.Files = files

	now := c.Now().Unix()
	statted := 0
	var newest int64
	ages, since, err := c.Store.UpdateDirty(row.Key, dirtyPaths, func(p string) int64 {
		// A path seen dirty for the first time: assume it became dirty when it
		// was last modified, so work from before the agent ran still gets an age.
		if statted >= maxStat {
			return now
		}
		statted++
		fi, err := os.Lstat(filepath.Join(f.Path, filepath.FromSlash(p)))
		if err != nil {
			return now
		}
		return min(now, fi.ModTime().Unix())
	})
	if err != nil {
		return err
	}
	_ = ages
	snap.DirtySince = since
	if f.Kind == proto.KindLinkedWorktree {
		c.trackWork(ctx, f.Path, row.Key, st.Entries)
	}

	// Last activity: newest of index, HEAD reflog, and dirty-file mtimes we saw.
	for _, p := range []string{filepath.Join(dirs.GitDir, "index"), filepath.Join(dirs.GitDir, "logs", "HEAD")} {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().Unix() > newest {
			newest = fi.ModTime().Unix()
		}
	}
	for _, p := range dirtyPaths[:min(len(dirtyPaths), 200)] {
		if fi, err := os.Lstat(filepath.Join(f.Path, filepath.FromSlash(p))); err == nil && fi.ModTime().Unix() > newest {
			newest = fi.ModTime().Unix()
		}
	}
	snap.LastActivity = min(newest, now)
	c.detectAgent(ctx, f, row.Key, dirs, snap)
	return nil
}

func numstats(ctx context.Context, dir string) map[string][2]int {
	m := map[string][2]int{}
	for _, cached := range []bool{true, false} {
		ns, err := gitx.DiffNumstat(ctx, dir, cached)
		if err != nil {
			continue
		}
		for _, n := range ns {
			cur, ok := m[n.Path]
			if n.Added < 0 || (ok && cur[0] < 0) {
				m[n.Path] = [2]int{-1, -1}
				continue
			}
			m[n.Path] = [2]int{cur[0] + n.Added, cur[1] + n.Deleted}
		}
	}
	return m
}

// splitUpstream splits "origin/feature/x" into remote "origin", branch "feature/x",
// preferring the longest matching remote name (remote names may contain "/").
func splitUpstream(up string, remotes []gitx.Remote) (string, string) {
	best := ""
	for _, r := range remotes {
		if strings.HasPrefix(up, r.Name+"/") && len(r.Name) > len(best) {
			best = r.Name
		}
	}
	if best == "" {
		if i := strings.Index(up, "/"); i > 0 {
			return up[:i], up[i+1:]
		}
		return "", up
	}
	return best, strings.TrimPrefix(up, best+"/")
}

// maxRemotePairs bounds rev-list calls per repo for per-remote status.
const maxRemotePairs = 60

func (c *Collector) repoRefs(ctx context.Context, dir, key string, now int64, level proto.PrivacyLevel) (*proto.RepoRefs, error) {
	refs, err := gitx.ListRefs(ctx, dir)
	if err != nil {
		return nil, err
	}
	rr := &proto.RepoRefs{CheckoutKey: key, ObservedAt: now}
	// Commit subjects are message text: only at the levels that share paths.
	rr.Graph, _ = gitx.Graph(ctx, dir, proto.MaxGraphCommits, level >= proto.PrivacyPaths)
	if rr.Graph == nil {
		rr.Graph = []proto.GraphCommit{} // "no commits", not "can't send graphs"
	}

	remotes, _ := gitx.ListRemotes(ctx, dir)
	sort.Slice(remotes, func(i, j int) bool { return remotes[i].Name < remotes[j].Name })
	// Remote-tracking refs by remote, then branch.
	tracking := map[string]map[string]string{}
	for _, r := range remotes {
		tracking[r.Name] = map[string]string{}
	}
	for _, r := range refs {
		if !strings.HasPrefix(r.Name, "refs/remotes/") {
			continue
		}
		short := r.Short()
		for name, m := range tracking {
			if strings.HasPrefix(short, name+"/") {
				m[strings.TrimPrefix(short, name+"/")] = r.OID
			}
		}
	}
	dirs, _ := gitx.ResolveDirs(ctx, dir)
	for _, r := range remotes {
		ri := proto.RemoteInfo{Name: r.Name, URL: gitx.NormalizeRemote(r.URL, c.Resolve)}
		for b, oid := range tracking[r.Name] {
			if b == "HEAD" || len(ri.Heads) >= proto.MaxRemoteHeads {
				continue
			}
			if ri.Heads == nil {
				ri.Heads = map[string]string{}
			}
			ri.Heads[b] = oid
		}
		if dirs.CommonDir != "" {
			ri.UpdatedAt = newestMtime(filepath.Join(dirs.CommonDir, "logs", "refs", "remotes", r.Name))
		}
		rr.Remotes = append(rr.Remotes, ri)
	}
	if dirs.CommonDir != "" {
		if fi, err := os.Stat(filepath.Join(dirs.CommonDir, "FETCH_HEAD")); err == nil {
			rr.FetchedAt = fi.ModTime().Unix()
		}
	}

	defName, defOID := gitx.RemoteDefault(ctx, dir)
	bases := map[string]*proto.BranchBase{} // this pass's, by branch tip
	newBases := 0
	pairs := 0
	for _, r := range refs {
		if !strings.HasPrefix(r.Name, "refs/heads/") {
			continue
		}
		b := proto.Branch{
			Name: r.Short(), OID: r.OID, Ahead: r.Ahead, Behind: r.Behind,
			UpstreamGone: r.UpstreamGone, CommittedAt: r.CommittedAt,
		}
		if r.Upstream != "" {
			b.Upstream = strings.TrimPrefix(r.Upstream, "refs/remotes/")
		}
		for _, rem := range remotes {
			oid, ok := tracking[rem.Name][b.Name]
			if !ok {
				continue
			}
			br := proto.BranchRemote{Remote: rem.Name}
			if oid != b.OID {
				if pairs >= maxRemotePairs {
					continue
				}
				pairs++
				br.Ahead, br.Behind, _ = gitx.AheadBehind(ctx, dir, b.OID, oid)
			}
			b.OnRemotes = append(b.OnRemotes, br)
		}
		if defOID != "" && b.Name != defName {
			b.Base = c.branchBase(ctx, dir, key, b.OID, defName, defOID, bases, &newBases)
		}
		rr.Branches = append(rr.Branches, b)
	}
	c.mu.Lock()
	c.bases[key] = baseCache{def: defName + "@" + defOID, byTip: bases}
	c.mu.Unlock()
	return rr, nil
}

// maxNewBases bounds the branch points worked out in one pass over a repo;
// the rest follow in later ones.
const maxNewBases = 100

// baseCache is the branch points of one repo, valid while its default
// branch's tip stays def.
type baseCache struct {
	def   string
	byTip map[string]*proto.BranchBase
}

// branchBase finds where the commit tip left the default branch. Two git
// calls, made only when the branch or the default branch has moved. seen
// collects this pass's results and becomes the next one's cache.
func (c *Collector) branchBase(ctx context.Context, dir, key, tip, defName, defOID string, seen map[string]*proto.BranchBase, fresh *int) *proto.BranchBase {
	if b, ok := seen[tip]; ok {
		return b
	}
	c.mu.Lock()
	old := c.bases[key]
	c.mu.Unlock()
	if b, ok := old.byTip[tip]; ok && old.def == defName+"@"+defOID {
		seen[tip] = b
		return b
	}
	if *fresh >= maxNewBases {
		return nil
	}
	*fresh++
	var b *proto.BranchBase
	if oid := gitx.MergeBase(ctx, dir, tip, defOID); oid != "" {
		b = &proto.BranchBase{Branch: defName, OID: oid}
		var err error
		if b.Ahead, b.Behind, err = gitx.AheadBehind(ctx, dir, tip, defOID); err != nil {
			return nil
		}
	}
	seen[tip] = b
	return b
}

// newestMtime is the newest modification time of any file under dir (reflogs
// are appended on every fetch or push that moves a ref), or 0.
func newestMtime(dir string) int64 {
	var newest int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().Unix() > newest {
			newest = fi.ModTime().Unix()
		}
		return nil
	})
	return newest
}

func (c *Collector) displayPath(p string) string {
	if c.HidePaths {
		return filepath.Base(p)
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		if p == h {
			return "~"
		}
		if strings.HasPrefix(p, h+string(filepath.Separator)) {
			return "~" + string(filepath.Separator) + strings.TrimPrefix(p, h+string(filepath.Separator))
		}
	}
	return p
}

func isTemp(p string) bool {
	for _, t := range []string{os.TempDir(), "/tmp", "/var/tmp", "/private/tmp", "/private/var/folders"} {
		if t != "" && (p == t || strings.HasPrefix(p, strings.TrimSuffix(t, string(filepath.Separator))+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// historyFor returns the history fingerprints at HEAD oid, reusing the last
// computed (or last sent) ones while HEAD hasn't moved.
func (c *Collector) historyFor(ctx context.Context, dir string, row *CheckoutRow, oid string) *proto.History {
	c.mu.Lock()
	cached, ok := c.history[row.Key]
	c.mu.Unlock()
	if ok && cached.oid == oid {
		return cached.h
	}
	var h *proto.History
	var last proto.Snapshot
	if row.LastSnapshot != "" && json.Unmarshal([]byte(row.LastSnapshot), &last) == nil &&
		last.Head.OID == oid && last.RepoHints.History != nil {
		h = last.RepoHints.History
	} else {
		var err error
		if h, err = gitx.History(ctx, dir); err != nil {
			return nil
		}
	}
	c.mu.Lock()
	c.history[row.Key] = historyAt{oid, h}
	c.mu.Unlock()
	return h
}
