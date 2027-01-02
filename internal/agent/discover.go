package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/Jacob-Rose/stray/internal/gitx"
	"github.com/Jacob-Rose/stray/internal/proto"
)

// skipDirs are never descended into while looking for repos.
var skipDirs = map[string]bool{
	"node_modules": true, ".venv": true, "venv": true, "__pycache__": true,
	"target": true, "dist": true, "build": true, ".next": true, ".nuxt": true,
	".cache": true, ".gradle": true, "Pods": true, ".terraform": true, ".tox": true,
	".mypy_cache": true, ".pytest_cache": true, "vendor": true, ".git": true,
	"_deps":        true, // CMake FetchContent clones of dependencies
	"$RECYCLE.BIN": true, "System Volume Information": true, ".Trash": true, ".Trashes": true,
}

const maxDepth = 8

// Found is one checkout discovered on disk.
type Found struct {
	Path     string // worktree root (real path)
	Kind     proto.CheckoutKind
	MainPath string // linked worktrees: the main worktree
	Root     Root   // governing root (privacy, volume)
	Missing  bool   // registered linked worktree whose directory is gone
	Locked   bool
	LockMsg  string
	Prunable bool
	Super    string // submodules: the superproject's worktree
}

type Discovery struct {
	Checkouts  []Found
	Containers []string // non-repo directories inside roots (watched for new clones)
	Offline    []Root   // roots on a removable volume that isn't plugged in
	Gone       []Root   // roots on a fixed disk whose folder no longer exists (deleted or moved)
	// Denied lists folders (a root or one inside it) that exist but this
	// process may not read. On macOS that is usually privacy protection:
	// a background job needs Full Disk Access for ~/Documents, ~/Desktop,
	// ~/Downloads and iCloud Drive, which a Terminal already has.
	Denied []string
}

// IsDenied reports a permission error (EACCES, or EPERM from macOS privacy
// protection), as opposed to a folder that doesn't exist.
func IsDenied(err error) bool {
	return err != nil && errors.Is(err, fs.ErrPermission)
}

// Discover walks every root for repositories, adds the submodules the user
// owns (see ownedSubmodules), then asks each main repo for its linked
// worktrees, which may live anywhere on disk (agent worktrees often do).
// owners is the server's list of the user's "host/owner" namespaces.
func Discover(ctx context.Context, roots []Root, owners []string) Discovery {
	var d Discovery
	seen := map[string]bool{}
	var mains []Found

	for _, r := range roots {
		if r.Privacy == proto.PrivacyOff {
			continue
		}
		if _, err := os.Stat(r.Path); err != nil {
			if IsDenied(err) {
				d.Denied = append(d.Denied, r.Path)
				continue
			}
			if RootMaybeOffline(r) {
				d.Offline = append(d.Offline, r)
			} else {
				d.Gone = append(d.Gone, r)
			}
			continue
		}
		walk(r.Path, 0, false, r, &d, seen, &mains)
	}
	addSubmodules(ctx, owners, &d, seen, &mains)

	for _, m := range mains {
		if ctx.Err() != nil {
			break
		}
		wts, err := gitx.ListWorktrees(ctx, m.Path)
		if err != nil {
			continue
		}
		for _, w := range wts[min(1, len(wts)):] { // first entry is the main worktree
			if w.Bare || foreignPath(w.Path) {
				// A worktree created by another OS on a shared drive or dual
				// boot (a Windows "C:/..." path seen from Linux, or "/home/..."
				// seen from Windows). The agent over there reports it; here it
				// would only look falsely "missing".
				continue
			}
			p := realPath(w.Path)
			if seen[p] {
				// Already found by the walk; fill in worktree metadata.
				for i := range d.Checkouts {
					if d.Checkouts[i].Path == p {
						d.Checkouts[i].MainPath = m.Path
						d.Checkouts[i].Locked, d.Checkouts[i].LockMsg, d.Checkouts[i].Prunable = w.Locked, w.LockReason, w.Prunable
					}
				}
				continue
			}
			seen[p] = true
			_, statErr := os.Stat(p)
			d.Checkouts = append(d.Checkouts, Found{
				Path: p, Kind: proto.KindLinkedWorktree, MainPath: m.Path, Root: m.Root,
				Missing: statErr != nil, Locked: w.Locked, LockMsg: w.LockReason, Prunable: w.Prunable,
			})
		}
	}
	return d
}

func walk(dir string, depth int, inRepo bool, root Root, d *Discovery, seen map[string]bool, mains *[]Found) {
	isRepo, linked := repoAt(dir)
	if isRepo {
		p := realPath(dir)
		if !seen[p] {
			seen[p] = true
			f := Found{Path: p, Kind: proto.KindMain, Root: root}
			if linked {
				f.Kind = proto.KindLinkedWorktree
			} else {
				*mains = append(*mains, f)
			}
			d.Checkouts = append(d.Checkouts, f)
		}
		inRepo = true
	} else if !inRepo {
		d.Containers = append(d.Containers, dir)
	}
	if depth >= maxDepth {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if IsDenied(err) {
			d.Denied = append(d.Denied, dir)
		}
		return
	}
	for _, e := range entries {
		if !e.IsDir() || skipDirs[e.Name()] {
			continue
		}
		// Only descend into non-repo dirs, or into repos looking for nested repos.
		walk(filepath.Join(dir, e.Name()), depth+1, inRepo, root, d, seen, mains)
	}
}

// addSubmodules adds the initialized submodules of every checkout found so far
// whose remote the user owns, recursively. Other submodules (third-party
// code) stay untracked: their state shows up as a dirty entry in the parent.
// They're listed from .gitmodules rather than found by the walk, because
// they often live in folders the walk skips (vendor/, deep paths).
func addSubmodules(ctx context.Context, owners []string, d *Discovery, seen map[string]bool, mains *[]Found) {
	own := map[string]bool{}
	for _, o := range owners {
		own[strings.ToLower(o)] = true
	}
	queue := append([]Found(nil), d.Checkouts...)
	for len(queue) > 0 && ctx.Err() == nil {
		parent := queue[0]
		queue = queue[1:]
		if parent.Missing {
			continue
		}
		var superOwners map[string]bool // fallback, loaded on first need
		for _, p := range submodulePaths(ctx, parent.Path) {
			if isRepo, _ := repoAt(p); !isRepo && !isSubmoduleCheckout(p) {
				continue // not initialized
			}
			rp := realPath(p)
			if seen[rp] {
				continue
			}
			subOwners := remoteOwners(ctx, rp)
			match := own
			if len(own) == 0 {
				if superOwners == nil {
					superOwners = remoteOwners(ctx, parent.Path)
				}
				match = superOwners
			}
			if !anyIn(subOwners, match) {
				continue
			}
			seen[rp] = true
			f := Found{Path: rp, Kind: proto.KindMain, Root: parent.Root, Super: parent.Path}
			d.Checkouts = append(d.Checkouts, f)
			*mains = append(*mains, f)
			queue = append(queue, f)
		}
	}
}

// submodulePaths lists the submodule folders .gitmodules declares in a
// worktree (absolute paths), or nothing when it has none.
func submodulePaths(ctx context.Context, dir string) []string {
	gm := filepath.Join(dir, ".gitmodules")
	if _, err := os.Stat(gm); err != nil {
		return nil
	}
	out, err := gitx.Run(ctx, dir, "config", "-z", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		return nil
	}
	var paths []string
	for _, rec := range strings.Split(string(out), "\x00") {
		_, val, ok := strings.Cut(rec, "\n")
		val = strings.TrimSpace(val)
		if !ok || val == "" || filepath.IsAbs(val) || strings.HasPrefix(filepath.Clean(filepath.FromSlash(val)), "..") {
			continue
		}
		paths = append(paths, filepath.Join(dir, filepath.FromSlash(val)))
	}
	return paths
}

// isSubmoduleCheckout reports an initialized submodule: a .git file pointing
// into the superproject's modules/.
func isSubmoduleCheckout(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	target := strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	_, err = os.Stat(filepath.Join(target, "HEAD"))
	return err == nil
}

var discoverResolve = sync.OnceValue(gitx.SSHConfigResolver)

// remoteOwners is the set of "host/owner" its remotes point under.
func remoteOwners(ctx context.Context, dir string) map[string]bool {
	rs, _ := gitx.ListRemotes(ctx, dir)
	m := map[string]bool{}
	for _, r := range rs {
		if o := remoteOwner(gitx.NormalizeRemote(r.URL, discoverResolve())); o != "" {
			m[o] = true
		}
	}
	return m
}

// remoteOwner turns "host/owner/name" into "host/owner" (lowercase); GitLab
// subgroups stay part of the owner, as the server's repoOwner keeps them.
func remoteOwner(norm string) string {
	i := strings.LastIndex(norm, "/")
	if i <= 0 || !strings.Contains(norm[:i], "/") {
		return ""
	}
	return strings.ToLower(norm[:i])
}

func anyIn(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// repoAt reports whether dir is a checkout root. Submodules are skipped here
// (addSubmodules adds the ones the user owns).
func repoAt(dir string) (isRepo, linked bool) {
	gp := filepath.Join(dir, ".git")
	fi, err := os.Lstat(gp)
	if err != nil {
		return false, false
	}
	if fi.IsDir() {
		_, err := os.Stat(filepath.Join(gp, "HEAD"))
		return err == nil, false
	}
	b, err := os.ReadFile(gp)
	if err != nil {
		return false, false
	}
	target := filepath.ToSlash(strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:")))
	switch {
	case strings.Contains(target, "/modules/"):
		return false, false
	case strings.Contains(target, "/worktrees/"):
		return true, true
	}
	return true, false
}

// foreignPath reports a path that belongs to a different OS, as git lists a
// worktree that was created on the other side of a dual boot or shared drive.
func foreignPath(p string) bool { return foreignPathOn(runtime.GOOS, p) }

// foreignPathOn is foreignPath for a given OS. On Windows that's a path with
// no drive ("/home/..."; "//server/share" is a native UNC path). On Unix it's
// a drive path, which git renders as "<gitdir>/C:/Users/...".
func foreignPathOn(goos, p string) bool {
	s := p
	if goos == "windows" {
		s = strings.ReplaceAll(p, `\`, "/")
		return strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//")
	}
	for i := 0; i+3 < len(s); i++ {
		if s[i] == '/' && isLetter(s[i+1]) && s[i+2] == ':' && s[i+3] == '/' {
			return true
		}
	}
	return len(s) >= 3 && isLetter(s[0]) && s[1] == ':' && s[2] == '/'
}

func isLetter(b byte) bool { return (b|0x20) >= 'a' && (b|0x20) <= 'z' }

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// --- locators and volumes ---

// Locator identifies a checkout across agent restarts. Checkouts on a marked
// removable volume are keyed by volume UUID + relative path, so the same drive
// gives the same keys on any computer.
func Locator(path string, r Root) string {
	if r.VolumeUUID != "" && r.VolumeRoot != "" {
		if rel, err := filepath.Rel(r.VolumeRoot, path); err == nil && !strings.HasPrefix(rel, "..") {
			return "vol:" + r.VolumeUUID + ":" + filepath.ToSlash(rel)
		}
	}
	return "path:" + path
}

const volumeMarker = ".stray-volume"

type volumeFile struct {
	UUID string `json:"uuid"`
}

// readVolume returns the ID a drive was marked with, or "".
func readVolume(mount string) string {
	b, err := os.ReadFile(filepath.Join(mount, volumeMarker))
	if os.IsNotExist(err) {
		b, err = adoptVolumeMarker(mount)
	}
	var v volumeFile
	if err != nil || json.Unmarshal(b, &v) != nil {
		return ""
	}
	return v.UUID
}

// EnsureVolume returns (uuid, mountpoint) if path is on a removable-looking
// volume, creating the marker file at the mount point if needed. Returns empty
// strings for fixed disks or if the marker can't be written.
func EnsureVolume(path string) (string, string) {
	mp := mountPoint(path)
	if mp == "" || !removableMount(mp) {
		return "", ""
	}
	marker := filepath.Join(mp, volumeMarker)
	if id := readVolume(mp); id != "" {
		return id, mp
	}
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	v := volumeFile{UUID: hex.EncodeToString(buf)}
	b, _ := json.Marshal(v)
	if err := os.WriteFile(marker, b, 0o644); err != nil {
		return "", ""
	}
	return v.UUID, mp
}

// RemovableMount returns the mount point of path when it's on a
// removable-looking volume (what EnsureVolume would mark), without writing
// anything.
func RemovableMount(path string) string {
	mp := mountPoint(path)
	if mp == "" || !removableMount(mp) {
		return ""
	}
	return mp
}

// RootMaybeOffline reports whether a root whose folder is missing may just be
// on a drive that isn't connected, rather than deleted or moved: it was added
// on a removable volume that isn't mounted where it was, or it lives where
// removable and network drives are mounted (a drive that couldn't be marked,
// or an empty mount point).
func RootMaybeOffline(r Root) bool {
	if r.VolumeUUID != "" {
		// Unless that very drive is plugged in: then the folder is gone.
		return readVolume(r.VolumeRoot) != r.VolumeUUID
	}
	p := filepath.Clean(r.Path)
	switch runtime.GOOS {
	case "linux", "freebsd", "openbsd", "netbsd":
		for _, pre := range []string{"/run/media/", "/media/", "/mnt/"} {
			if strings.HasPrefix(p+"/", pre) {
				return true
			}
		}
	case "darwin":
		return strings.HasPrefix(p, "/Volumes/")
	case "windows":
		sys := os.Getenv("SystemDrive")
		return len(p) < 2 || p[1] != ':' || !strings.EqualFold(p[:2], sys)
	}
	return false
}

func removableMount(mp string) bool {
	switch runtime.GOOS {
	case "linux":
		for _, p := range []string{"/run/media/", "/media/", "/mnt/"} {
			if strings.HasPrefix(mp+"/", p) && mp+"/" != p {
				return true
			}
		}
	case "darwin":
		return strings.HasPrefix(mp, "/Volumes/")
	case "windows":
		sys := os.Getenv("SystemDrive") // "C:"
		return len(mp) >= 2 && !strings.EqualFold(mp[:2], sys)
	}
	return false
}

// mountPoint finds the mount point containing path.
func mountPoint(path string) string {
	path = realPath(path)
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/proc/self/mountinfo")
		if err != nil {
			return ""
		}
		defer f.Close()
		best := ""
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 5 {
				continue
			}
			mp := unescapeMount(fields[4])
			if (path == mp || strings.HasPrefix(path, strings.TrimSuffix(mp, "/")+"/")) && len(mp) > len(best) {
				best = mp
			}
		}
		return best
	case "darwin":
		if strings.HasPrefix(path, "/Volumes/") {
			parts := strings.SplitN(path, "/", 4)
			if len(parts) >= 3 {
				return "/" + parts[1] + "/" + parts[2]
			}
		}
	case "windows":
		return filepath.VolumeName(path) + `\`
	}
	return ""
}

func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func runtimeGOOS() string { return runtime.GOOS }
