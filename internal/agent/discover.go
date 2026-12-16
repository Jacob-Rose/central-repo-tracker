package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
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
}

type Discovery struct {
	Checkouts  []Found
	Containers []string // non-repo directories inside roots (watched for new clones)
	Offline    []Root   // roots on a removable volume that isn't plugged in
	Gone       []Root   // roots on a fixed disk whose folder no longer exists (deleted or moved)
}

// Discover walks every root for repositories, then asks each main repo for its
// linked worktrees, which may live anywhere on disk (agent worktrees often do).
func Discover(ctx context.Context, roots []Root) Discovery {
	var d Discovery
	seen := map[string]bool{}
	var mains []Found

	for _, r := range roots {
		if r.Privacy == proto.PrivacyOff {
			continue
		}
		if _, err := os.Stat(r.Path); err != nil {
			if RootMaybeOffline(r) {
				d.Offline = append(d.Offline, r)
			} else {
				d.Gone = append(d.Gone, r)
			}
			continue
		}
		walk(r.Path, 0, false, r, &d, seen, &mains)
	}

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
				// A worktree created by another OS on a shared drive (e.g. a
				// Windows "C:/..." path seen from Linux). That machine's agent
				// reports it; here it would only look falsely "missing".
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

// repoAt reports whether dir is a checkout root. Submodules are skipped (their
// state shows up as a dirty entry in the parent).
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

// foreignPath reports a path that belongs to a different OS: a Windows drive
// path seen on Unix (git renders it as "<gitdir>/C:/Users/...").
func foreignPath(p string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	s := filepath.ToSlash(p)
	for i := 0; i+2 < len(s); i++ {
		if s[i] == '/' && i+3 < len(s) && isLetter(s[i+1]) && s[i+2] == ':' && s[i+3] == '/' {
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

const volumeMarker = ".repo-tracker-volume"

type volumeFile struct {
	UUID string `json:"uuid"`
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
	if b, err := os.ReadFile(marker); err == nil {
		var v volumeFile
		if json.Unmarshal(b, &v) == nil && v.UUID != "" {
			return v.UUID, mp
		}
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
		var v volumeFile
		b, err := os.ReadFile(filepath.Join(r.VolumeRoot, volumeMarker))
		return err != nil || json.Unmarshal(b, &v) != nil || v.UUID != r.VolumeUUID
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
