package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/Jacob-Rose/stray/internal/gitx"
	"github.com/Jacob-Rose/stray/internal/proto"
)

// Daemon is the long-running agent: it watches tracked checkouts for changes
// (event-driven, no polling), re-collects only the checkout that changed, and
// keeps the server in sync.
type Daemon struct {
	St  *Store
	Log *slog.Logger

	now func() time.Time // tests: the clock sleep is noticed by; nil = time.Now

	// Tunables (tests shorten them).
	Quiet          time.Duration // debounce: wait for this much quiet…
	MaxWait        time.Duration // …but never longer than this
	HeartbeatEvery time.Duration
	ReconcileEvery time.Duration
	BackstopEvery  time.Duration // full rescan safety net; 0 = off

	Coll   *Collector // optional; built from the store when nil
	OnIdle func()     // tests: called after each batch of collects is queued
	onTick func()     // tests: called on each debounce tick

	coll      *Collector // guarded by mu: replaced when the config changes
	client    *Client
	w         *fsnotify.Watcher
	signalDir string // the CLI writes Store.ConfigChanged's file here

	mu         sync.Mutex
	byPath     map[string]*watched // worktree path → state
	byKey      map[string]string   // checkout key → path
	dirOwners  map[string][]string // watched dir → checkout paths affected
	gitDirs    map[string]bool     // watched dirs that are git metadata
	containers map[string]Root     // non-repo dirs inside roots (new clones appear here)
	offline    map[string]bool     // ancestor dirs watched for an unplugged root to return
	pending    map[string]*pend
	fullAt     time.Time       // a debounced full rescan is due (new clone, new worktree…)
	touched    map[string]bool // where the changes behind fullAt were (see rescanNear)
	rescanAll  bool            // that rescan can't be limited to touched
	reload     bool            // the config changed: rebuild the collector at the next full scan
	budget     int
	denied     map[string]bool // folders the last full scan couldn't read (warned once)

	work  chan string // checkout paths to collect
	flush chan struct{}
	full  chan struct{}
	wake  chan struct{} // something became pending: start the debounce ticker
}

type watched struct {
	f          Found
	dirs       Dirs
	treeOK     bool // working-tree watches installed
	lastChange time.Time
}

// Dirs is the subset of gitx.Dirs the daemon needs.
type Dirs = gitx.Dirs

type pend struct {
	first, last time.Time
	paths       map[string]bool // working-tree paths (relative) seen
	meta        bool            // a git metadata change (always collect)
}

func NewDaemon(st *Store, log *slog.Logger) *Daemon {
	return &Daemon{
		St: st, Log: log,
		Quiet: 2 * time.Second, MaxWait: 30 * time.Second,
		HeartbeatEvery: 5 * time.Minute, ReconcileEvery: 15 * time.Minute, BackstopEvery: 12 * time.Hour,
	}
}

func (d *Daemon) Run(ctx context.Context) error {
	var err error
	if d.coll = d.Coll; d.coll == nil {
		if d.coll, err = NewCollector(d.St); err != nil {
			return err
		}
	}
	d.coll.indexes = newIndexCopies(filepath.Join(d.St.dir, indexCopiesDir))
	d.client, err = ClientFromStore(d.St)
	if err != nil && !errors.Is(err, ErrNotEnrolled) {
		return err
	}
	if d.client == nil {
		d.Log.Warn("not enrolled: tracking locally only (stray enroll <server> <code> to sync)")
	}
	if d.w, err = fsnotify.NewBufferedWatcher(4096); err != nil {
		return err
	}
	defer d.w.Close()
	d.byPath, d.byKey = map[string]*watched{}, map[string]string{}
	d.dirOwners, d.gitDirs = map[string][]string{}, map[string]bool{}
	d.containers, d.offline = map[string]Root{}, map[string]bool{}
	d.pending, d.touched = map[string]*pend{}, map[string]bool{}
	d.work = make(chan string, 1024)
	d.flush = make(chan struct{}, 1)
	d.full = make(chan struct{}, 1)
	d.wake = make(chan struct{}, 1)
	d.budget = watchBudget()

	// `stray add`, `stray ignore`, `stray config` … signal through this directory.
	d.signalDir = d.St.SignalDir()
	if err := os.MkdirAll(d.signalDir, 0o700); err == nil {
		if err := d.w.Add(d.signalDir); err != nil {
			d.Log.Warn("can't watch for config changes; restart the service after changing roots", "err", err)
		}
	}

	// Check in before the scan and the uploads, which can take minutes: after
	// an update the server would go on showing the old version until then.
	var wg sync.WaitGroup
	if d.client != nil {
		wg.Add(1)
		go func() { defer wg.Done(); d.heartbeat(ctx) }()
	}

	if err := d.fullScan(ctx); err != nil {
		return err
	}

	for i := 0; i < max(1, Workers/2); i++ {
		wg.Add(1)
		go func() { defer wg.Done(); d.worker(ctx) }()
	}
	wg.Add(2)
	go func() { defer wg.Done(); d.syncLoop(ctx) }()
	go func() { defer wg.Done(); d.hintLoop(ctx) }()

	d.eventLoop(ctx)
	wg.Wait()
	return nil
}

// --- scanning & watch setup ---

func (d *Daemon) fullScan(ctx context.Context) error {
	start := time.Now()
	if err := d.reloadConfig(); err != nil {
		return err
	}
	// Watches go up before anything is collected: a change is either in the
	// snapshot or raises an event (at worst both: one extra collect).
	rep, err := scanThen(ctx, d.St, d.collector(), true, func(rep *ScanReport) map[string]bool { d.rewatch(ctx, rep); return nil })
	if err != nil {
		return err
	}
	d.kickFlush()
	d.reportDenied(rep.Discovery.Denied)
	d.Log.Info("scan complete", "checkouts", len(rep.Found), "queued", rep.Queued,
		"tree_watches", d.treeWatches(), "budget", d.budget, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// reportDenied warns about each tracked folder the agent can't read, once
// while it stays that way, and notes when access comes back. Without it a
// background job blocked by macOS privacy protection looks merely idle.
func (d *Daemon) reportDenied(dirs []string) {
	now := map[string]bool{}
	for _, dir := range dirs {
		now[dir] = true
		if !d.denied[dir] {
			d.Log.Warn("can't read tracked folder: its repos aren't scanned", "path", dir, "fix", AccessHint())
		}
	}
	for dir := range d.denied {
		if !now[dir] {
			d.Log.Info("tracked folder readable again", "path", dir)
		}
	}
	d.denied = now
}

// AccessHint says how to let the agent read a folder it was denied.
func AccessHint() string {
	if runtime.GOOS == "darwin" {
		return "macOS blocks background jobs from Documents, Desktop, Downloads and iCloud Drive: " +
			"approve the prompt, or add the stray program under System Settings > Privacy & Security > Full Disk Access, " +
			"then run: launchctl kickstart -k gui/$(id -u)/dev.repo-tracker.agent"
	}
	return "check the folder's permissions for the user running Stray"
}

// rewatch replaces every watch with ones for what a full scan discovered.
func (d *Daemon) rewatch(ctx context.Context, rep *ScanReport) {
	d.mu.Lock()
	// Rebuild watches from scratch: simplest way to stay correct.
	for dir := range d.dirOwners {
		_ = d.w.Remove(dir)
	}
	for dir := range d.containers {
		_ = d.w.Remove(dir)
	}
	for dir := range d.offline {
		_ = d.w.Remove(dir)
	}
	d.byPath, d.byKey = map[string]*watched{}, map[string]string{}
	d.dirOwners, d.gitDirs = map[string][]string{}, map[string]bool{}
	d.containers, d.offline = map[string]Root{}, map[string]bool{}
	d.mu.Unlock()

	// Most recently active checkouts (as of their last snapshot) get
	// working-tree watches first, so if the budget runs out it's the dormant
	// ones that only get git-level events.
	found := append([]Found(nil), rep.Found...)
	resKey, act := map[string]string{}, map[string]int64{}
	for _, f := range found {
		row, err := d.St.CheckoutFor(Locator(f.Path, f.Root), f.Path)
		if err != nil {
			continue
		}
		resKey[f.Path] = row.Key
		var last proto.Snapshot
		if row.LastSnapshot != "" && json.Unmarshal([]byte(row.LastSnapshot), &last) == nil {
			act[f.Path] = last.LastActivity
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return act[found[i].Path] > act[found[j].Path] })

	for _, f := range found {
		d.watchCheckout(ctx, f, resKey[f.Path])
	}
	for _, c := range rep.Discovery.Containers {
		d.watchContainer(c, rootFor(c, rep))
	}
	for _, r := range append(rep.Discovery.Offline, rep.Discovery.Gone...) {
		d.watchForReturn(r.Path)
	}
}

// reloadConfig rebuilds the collector from the store when the CLI changed the
// config (overrides, deny list, path hashing are read once per collector).
// Roots need no reload: every full scan reads them.
func (d *Daemon) reloadConfig() error {
	d.mu.Lock()
	reload, old := d.reload, d.coll
	d.reload = false
	d.mu.Unlock()
	if !reload {
		return nil
	}
	c, err := NewCollector(d.St)
	if err != nil {
		return err
	}
	// Keep what isn't configuration (tests inject these).
	c.Resolve, c.Now, c.LocalView = old.Resolve, old.Now, old.LocalView
	c.indexes = old.indexes
	d.mu.Lock()
	d.coll = c
	d.mu.Unlock()
	d.Log.Info("config changed; rescanning")
	return nil
}

func (d *Daemon) collector() *Collector {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.coll
}

func rootFor(dir string, rep *ScanReport) Root {
	for _, f := range rep.Found {
		if under(dir, f.Root.Path) {
			return f.Root
		}
	}
	// Its root has no checkouts yet, so its level isn't known here: say the
	// least until the next full scan.
	return Root{Path: dir, Privacy: proto.PrivacyMeta}
}

func (d *Daemon) addWatch(dir, owner string, git bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.dirOwners[dir]; !ok {
		if err := d.w.Add(dir); err != nil {
			return false
		}
	}
	for _, o := range d.dirOwners[dir] {
		if o == owner {
			return true
		}
	}
	d.dirOwners[dir] = append(d.dirOwners[dir], owner)
	if git {
		d.gitDirs[dir] = true
	}
	return true
}

func (d *Daemon) watchCheckout(ctx context.Context, f Found, key string) {
	if f.Missing {
		return
	}
	dirs, err := gitx.ResolveDirs(ctx, f.Path)
	if err != nil {
		return
	}
	w := &watched{f: f, dirs: dirs}
	d.mu.Lock()
	d.byPath[f.Path] = w
	if key != "" {
		d.byKey[key] = f.Path
	}
	d.mu.Unlock()

	// Git metadata: this worktree's git dir (HEAD, index, rebase state) …
	d.addWatch(dirs.GitDir, f.Path, true)
	// … and the shared dir: packed-refs, refs/heads/**, refs/remotes/**,
	// refs/stash, worktrees/. Never objects/.
	if dirs.CommonDir != dirs.GitDir {
		d.addWatch(dirs.CommonDir, f.Path, true)
	}
	for _, sub := range []string{"refs", "refs/heads", "refs/remotes", "worktrees"} {
		walkDirs(filepath.Join(dirs.CommonDir, sub), 6, func(p string) bool {
			d.addWatch(p, f.Path, true)
			return true
		})
	}

	if !treeWatchSupported() {
		return
	}
	ignored, _ := gitx.IgnoredDirs(ctx, f.Path)
	skip := map[string]bool{}
	for _, i := range ignored {
		skip[filepath.Join(f.Path, filepath.FromSlash(strings.TrimSuffix(i, "/")))] = true
	}
	// Count first, so a checkout is either fully watched or not at all.
	var dirsToWatch []string
	walkDirs(f.Path, 64, func(p string) bool {
		if p != f.Path && (skip[p] || treeSkip[filepath.Base(p)] || hasGit(p)) {
			return false
		}
		dirsToWatch = append(dirsToWatch, p)
		return true
	})
	if d.treeWatches()+len(dirsToWatch) > d.budget {
		d.Log.Info("watch budget reached; working-tree edits here are caught on the next git event or rescan", "path", f.Path)
		return
	}
	for _, p := range dirsToWatch {
		d.addWatch(p, f.Path, false)
	}
	w.treeOK = true
}

// treeSkip: directories never watched even if git doesn't ignore them.
// Everything else that's ignored is pruned via git itself.
var treeSkip = map[string]bool{".git": true, "node_modules": true}

func hasGit(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// walkDirs visits dir and its subdirectories (depth-limited). visit returns
// false to skip a subtree. Symlinks are not followed.
func walkDirs(dir string, depth int, visit func(string) bool) {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return
	}
	if !visit(dir) || depth == 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != ".git" && e.Name() != "objects" {
			walkDirs(filepath.Join(dir, e.Name()), depth-1, visit)
		}
	}
}

func (d *Daemon) watchContainer(dir string, r Root) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.w.Add(dir); err == nil {
		d.containers[dir] = r
	}
}

// watchForReturn watches the nearest existing ancestor of an unplugged root,
// so plugging the drive back in triggers a rescan (no polling).
func (d *Daemon) watchForReturn(path string) {
	p := filepath.Dir(path)
	for {
		if _, err := os.Stat(p); err == nil {
			break
		}
		parent := filepath.Dir(p)
		if parent == p {
			return
		}
		p = parent
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.w.Add(p); err == nil {
		d.offline[p] = true
	}
}

// --- events ---

func (d *Daemon) eventLoop(ctx context.Context) {
	// Drives debounce deadlines. It runs only while something is pending, so
	// an idle agent never wakes the CPU.
	tick := time.NewTicker(debounceTick)
	defer tick.Stop()
	ticking := true // whatever became pending before the loop started
	backstop := (<-chan time.Time)(nil)
	if d.BackstopEvery > 0 {
		t := time.NewTicker(d.BackstopEvery)
		defer t.Stop()
		backstop = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-d.w.Events:
			if !ok {
				return
			}
			d.handle(ctx, ev)
		case err, ok := <-d.w.Errors:
			if !ok {
				return
			}
			// Overflow means events were lost: rescan everything once.
			d.Log.Warn("watcher error; rescanning", "err", err)
			d.requestFull()
		case <-d.wake:
			// Not while it's running: a steady stream of events would keep
			// pushing the next tick back.
			if !ticking {
				tick.Reset(debounceTick)
				ticking = true
			}
		case <-tick.C:
			if d.onTick != nil {
				d.onTick()
			}
			// Anything marked after this returns has sent a wake of its own.
			if d.firePending(ctx); !d.anyPending() {
				tick.Stop()
				ticking = false
			}
		case <-backstop:
			d.requestFull()
		case <-d.full:
			if err := d.fullScan(ctx); err != nil && ctx.Err() == nil {
				d.Log.Error("rescan", "err", err)
			}
		}
	}
}

// debounceTick is how often pending changes are checked against Quiet and MaxWait.
const debounceTick = 500 * time.Millisecond

// startTicking makes the event loop check pending changes until none are left.
// Call it after recording one, from any goroutine.
func (d *Daemon) startTicking() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *Daemon) anyPending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.pending) > 0 || !d.fullAt.IsZero()
}

// rescanSoon asks for a full rescan once the filesystem goes quiet, so a
// clone or `git worktree add` in progress is seen whole.
func (d *Daemon) rescanSoon() {
	d.mu.Lock()
	d.fullAt = time.Now()
	d.mu.Unlock()
	d.startTicking()
}

// rescanNear is rescanSoon for a change in which checkouts exist (a clone, a
// worktree added or removed), at these paths: checkouts elsewhere keep their
// watches and aren't collected again.
func (d *Daemon) rescanNear(paths ...string) {
	d.mu.Lock()
	for _, p := range paths {
		d.touched[p] = true
	}
	d.mu.Unlock()
	d.rescanSoon()
}

// rescanEverything is rescanSoon when any checkout may be affected.
func (d *Daemon) rescanEverything() {
	d.mu.Lock()
	d.rescanAll = true
	d.mu.Unlock()
	d.rescanSoon()
}

func (d *Daemon) requestFull() {
	select {
	case d.full <- struct{}{}:
	default:
	}
}

func (d *Daemon) handle(ctx context.Context, ev fsnotify.Event) {
	name := ev.Name
	base := filepath.Base(name)
	dir := filepath.Dir(name)

	if dir == d.signalDir {
		if base == configChanged && (ev.Has(fsnotify.Create) || ev.Has(fsnotify.Write) || ev.Has(fsnotify.Rename)) {
			d.mu.Lock()
			d.reload = true
			d.mu.Unlock()
			d.rescanEverything() // debounced: `stray add` may change several things at once
		}
		return
	}

	d.mu.Lock()
	_, isContainer := d.containers[dir]
	isOffline := d.offline[dir]
	owners := append([]string(nil), d.dirOwners[dir]...)
	isGit := d.gitDirs[dir]
	selfOwners := d.dirOwners[name] // the event's path is itself a watched dir
	if len(selfOwners) > 0 && (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename)) {
		// Its watch went with it. Forget it, or a directory created there
		// later (switching branches does that) would look watched already.
		d.forgetTree(name)
	}
	d.mu.Unlock()

	if isOffline && ev.Has(fsnotify.Create) {
		d.rescanEverything() // a drive (or a parent of a root) appeared
		return
	}
	if isContainer && (ev.Has(fsnotify.Create) || ev.Has(fsnotify.Rename) || ev.Has(fsnotify.Remove)) {
		if fi, err := os.Stat(name); err != nil || fi.IsDir() {
			// New clone, folder moved in or out of a root.
			d.rescanNear(name)
			return
		}
	}
	if len(owners) == 0 {
		if len(selfOwners) > 0 && (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename)) {
			// A watched directory itself went away (e.g. a worktree deleted).
			d.rescanNear(selfOwners...)
		}
		return
	}

	if isGit {
		if strings.HasSuffix(base, ".lock") || base == "objects" || strings.HasPrefix(base, "tmp_") {
			return
		}
		// worktrees/ changed: a worktree was added or removed.
		if base == "worktrees" { // the first one added or the last removed
			d.rescanNear(owners...)
			return
		}
		if filepath.Base(dir) == "worktrees" {
			d.rescanNear(d.checkoutsOfGitDir(name)...)
			return
		}
		// Metadata of a linked worktree we don't know yet: the last rescan
		// ran while `git worktree add` was still writing it. Look again.
		if filepath.Base(filepath.Dir(dir)) == "worktrees" && len(d.checkoutsOfGitDir(dir)) == 0 {
			d.rescanNear()
			return
		}
		// New ref subdirectory (e.g. refs/heads/claude/): watch it too.
		if ev.Has(fsnotify.Create) {
			if fi, err := os.Stat(name); err == nil && fi.IsDir() {
				for _, o := range owners {
					d.addWatch(name, o, true)
				}
			}
		}
		for _, o := range d.affected(owners, dir, base) {
			d.mark(o, "", true)
		}
		return
	}

	// A repository created where there was none, or in place of another: a
	// nested one, or a checkout whose .git was replaced (dead watches).
	if base == ".git" && ev.Has(fsnotify.Create) {
		if owners[0] == dir {
			d.rescanNear(dir)
		} else {
			d.rescanNear() // the new repository is all there is to see
		}
	}

	// Working-tree event.
	for _, o := range owners {
		if ev.Has(fsnotify.Create) {
			if fi, err := os.Lstat(name); err == nil && fi.IsDir() {
				if hasGit(name) {
					d.rescanNear(name) // a nested repo appeared
					continue
				}
				d.watchNewTreeDir(ctx, o, name)
			}
		}
		rel, err := filepath.Rel(o, name)
		if err != nil {
			continue
		}
		d.mark(o, filepath.ToSlash(rel), false)
	}
}

// checkoutsOfGitDir is the watched checkouts whose own git dir this is: one,
// or none when it isn't known (yet).
func (d *Daemon) checkoutsOfGitDir(dir string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ps []string
	for p, w := range d.byPath {
		if filepath.Clean(w.dirs.GitDir) == filepath.Clean(dir) {
			ps = append(ps, p)
		}
	}
	return ps
}

// affected decides which checkouts a git-metadata event touches. Ref changes
// (refs/**, packed-refs) are shared by every worktree of the repository; the
// rest (HEAD, index, rebase state…) belongs to the worktree whose git dir it is.
func (d *Daemon) affected(owners []string, dir, base string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	set := map[string]bool{}
	for _, o := range owners {
		w := d.byPath[o]
		if w == nil {
			continue
		}
		shared := base == "packed-refs" || base == "config" ||
			strings.HasPrefix(dir+string(filepath.Separator), filepath.Join(w.dirs.CommonDir, "refs")+string(filepath.Separator))
		if !shared {
			if filepath.Clean(dir) == filepath.Clean(w.dirs.GitDir) || under(dir, w.dirs.GitDir) && w.dirs.GitDir != w.dirs.CommonDir {
				set[o] = true
			}
			continue
		}
		for p, other := range d.byPath {
			if other.dirs.CommonDir == w.dirs.CommonDir {
				set[p] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out
}

func (d *Daemon) watchNewTreeDir(ctx context.Context, owner, dir string) {
	rel, err := filepath.Rel(owner, dir)
	if err != nil || treeSkip[filepath.Base(dir)] {
		return
	}
	ign, err := gitx.CheckIgnored(ctx, owner, []string{filepath.ToSlash(rel) + "/"})
	if err != nil || len(ign) > 0 {
		return
	}
	walkDirs(dir, 32, func(p string) bool {
		if p != dir && (treeSkip[filepath.Base(p)] || hasGit(p)) {
			return false
		}
		if d.treeWatches() >= d.budget {
			return false
		}
		d.addWatch(p, owner, false)
		return true
	})
}

func (d *Daemon) mark(path, rel string, meta bool) {
	defer d.startTicking() // once it's recorded and mu is free
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.pending[path]
	now := time.Now()
	if p == nil {
		p = &pend{first: now, paths: map[string]bool{}}
		d.pending[path] = p
	}
	p.last = now
	p.meta = p.meta || meta
	if rel != "" && len(p.paths) < 256 {
		p.paths[rel] = true
	}
}

// firePending sends checkouts whose debounce window has closed to the workers.
func (d *Daemon) firePending(ctx context.Context) {
	now := time.Now()
	var ready []string
	var check []struct {
		path  string
		paths []string
	}
	d.mu.Lock()
	var near map[string]bool // a rescan limited to these is due
	if !d.fullAt.IsZero() && now.Sub(d.fullAt) >= d.Quiet {
		d.fullAt = time.Time{}
		if d.rescanAll || d.watchesShort() {
			d.requestFull()
		} else {
			near = d.touched
		}
		d.rescanAll, d.touched = false, map[string]bool{}
	}
	for path, p := range d.pending {
		if now.Sub(p.last) < d.Quiet && now.Sub(p.first) < d.MaxWait {
			continue
		}
		delete(d.pending, path)
		if p.meta || len(p.paths) >= 256 {
			ready = append(ready, path)
			continue
		}
		var ps []string
		for r := range p.paths {
			ps = append(ps, r)
		}
		check = append(check, struct {
			path  string
			paths []string
		}{path, ps})
	}
	d.mu.Unlock()
	if near != nil {
		if err := d.scanNear(ctx, near); err != nil && ctx.Err() == nil {
			d.Log.Error("rescan", "err", err)
		}
	}

	// Working-tree-only changes: skip the status run if every touched path is
	// gitignored (build output, logs, editor swap files in ignored dirs…).
	for _, c := range check {
		ign, err := gitx.CheckIgnored(ctx, c.path, c.paths)
		if err == nil && len(ign) == len(c.paths) {
			continue
		}
		ready = append(ready, c.path)
	}
	for _, p := range ready {
		select {
		case d.work <- p:
		default:
			d.requestFull() // queue overflow: fall back to one full scan
		}
	}
}

func (d *Daemon) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case path := <-d.work:
			d.collectOne(ctx, path)
		}
	}
}

func (d *Daemon) collectOne(ctx context.Context, path string) {
	d.mu.Lock()
	w := d.byPath[path]
	d.mu.Unlock()
	if w == nil {
		return
	}
	if _, err := os.Stat(path); err != nil {
		d.rescanNear(path) // checkout vanished
		return
	}
	res, err := d.collector().Collect(ctx, w.f)
	if err != nil {
		d.Log.Warn("collect", "path", path, "err", err)
		return
	}
	n, err := QueueResult(ctx, d.St, res)
	if err != nil {
		d.Log.Error("queue", "err", err)
		return
	}
	if n > 0 {
		d.Log.Debug("changed", "path", path, "items", n)
		d.kickFlush()
	}
	if d.OnIdle != nil {
		d.OnIdle()
	}
}

// --- server sync ---

func (d *Daemon) kickFlush() {
	select {
	case d.flush <- struct{}{}:
	default:
	}
}

func (d *Daemon) syncLoop(ctx context.Context) {
	if d.client == nil {
		<-ctx.Done()
		return
	}
	hb := time.NewTicker(d.HeartbeatEvery)
	defer hb.Stop()
	rec := time.NewTicker(d.ReconcileEvery)
	defer rec.Stop()
	backoff := time.Duration(0)
	lastBeat := d.wall()
	retry := (<-chan time.Time)(nil)

	doFlush := func() {
		if _, err := d.client.Flush(ctx, d.St); err != nil {
			backoff = min(max(backoff*2, 5*time.Second), 10*time.Minute)
			d.Log.Warn("upload failed; will retry", "in", backoff, "err", err, "queued", d.St.QueueDepth())
			retry = time.After(backoff)
			return
		}
		backoff, retry = 0, nil
	}
	reconcile := func() {
		if keys, err := d.client.ReconcileKeys(ctx, d.St); err == nil && len(keys) > 0 {
			d.Log.Info("server asked for checkouts again", "n", len(keys))
			doFlush()
			// Collect them now, so their refs (sent only on collection)
			// follow without waiting for the next change or backstop scan.
			for _, k := range keys {
				d.mu.Lock()
				path := d.byKey[k]
				d.mu.Unlock()
				if path != "" {
					d.mark(path, "", true)
				}
			}
		}
	}
	doFlush()
	reconcile()
	d.heartbeat(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.flush:
			if retry == nil {
				doFlush()
			}
		case <-retry:
			doFlush()
		case <-rec.C:
			reconcile()
		case <-hb.C:
			// A big gap between ticks means the machine slept: things may have
			// changed without events (e.g. a drive was swapped). Rescan.
			// By the wall clock: the monotonic one, which the tick's own time
			// is compared by, stands still during sleep on Linux and macOS.
			now := d.wall()
			if now.Sub(lastBeat) > 3*d.HeartbeatEvery {
				d.Log.Info("resumed from sleep; rescanning")
				d.requestFull()
			}
			lastBeat = now
			d.heartbeat(ctx)
		}
	}
}

// wall is the current time without Go's monotonic reading, so that Sub counts
// time spent asleep.
func (d *Daemon) wall() time.Time {
	if d.now != nil {
		return d.now().Round(0)
	}
	return time.Now().Round(0)
}

func (d *Daemon) heartbeat(ctx context.Context) {
	if _, err := d.client.Heartbeat(ctx, d.St, nil); err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Status == 401 {
			d.Log.Error("server rejected this device (revoked?). Re-enroll with stray enroll.")
		}
	}
}

func (d *Daemon) hintLoop(ctx context.Context) {
	if d.client == nil {
		<-ctx.Done()
		return
	}
	for ctx.Err() == nil {
		h, err := d.client.WaitHint(ctx)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}
		if h == nil {
			continue
		}
		if h.All {
			d.requestFull()
			continue
		}
		for _, k := range h.Rescan {
			d.mu.Lock()
			p := d.byKey[k]
			d.mu.Unlock()
			if p != "" {
				d.mark(p, "", true)
			}
		}
	}
}

// --- limits ---

func treeWatchSupported() bool {
	// fsnotify on macOS uses kqueue (one fd per file), which doesn't scale to
	// whole working trees; there only .git metadata is watched for now.
	return runtime.GOOS != "darwin"
}

// watchBudget is how many working-tree directory watches we allow ourselves:
// a quarter of the user's inotify limit on Linux, leaving room for IDEs.
func watchBudget() int {
	if v := os.Getenv("STRAY_WATCH_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches"); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
				return n / 4
			}
		}
		return 2048
	}
	return 16384
}
