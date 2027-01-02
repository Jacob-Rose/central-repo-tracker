// Package update replaces the program with the latest GitHub release.
//
// Releases are built by goreleaser (.goreleaser.yaml) with stable asset names
// (rt_<os>_<arch>.tar.gz / .zip, later stray_…) and a checksums.txt; every
// download is verified against that file before anything is replaced.
package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/version"
)

// Repo is where releases come from. Overridable for forks (STRAY_UPDATE_REPO).
var Repo = "Jacob-Rose/stray"

var BaseURL = "https://github.com"

var httpClient = &http.Client{Timeout: 2 * time.Minute}

var ErrNoRelease = errors.New("no release published yet")

func repo() string {
	if r := os.Getenv("STRAY_UPDATE_REPO"); r != "" {
		return r
	}
	return Repo
}

// Latest returns the newest release tag (e.g. "v0.2.0"). Releases are only
// published from tags on the stable branch (.github/workflows/release.yml),
// and GitHub never points "latest" at a pre-release. It follows the
// releases/latest redirect instead of using the API, so there's no rate limit.
func Latest(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, BaseURL+"/"+repo()+"/releases/latest", nil)
	c := *httpClient
	// Stop at the redirect to the release page. Any before it are GitHub's
	// for a renamed repo.
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if strings.Contains(next.URL.Path, "/releases/tag/") || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode/100 != 3 || !strings.Contains(loc, "/releases/tag/") {
		return "", ErrNoRelease
	}
	return loc[strings.LastIndex(loc, "/")+1:], nil
}

// Newer reports whether release tag is newer than the running version.
// Development builds ("dev", go install) are never auto-updated but can be
// updated explicitly.
func Newer(tag, current string) bool {
	t, ok1 := parse(tag)
	c, ok2 := parse(current)
	if !ok1 {
		return false
	}
	if !ok2 {
		return true
	}
	for i := range t {
		if t[i] != c[i] {
			return t[i] > c[i]
		}
	}
	return false
}

func IsRelease(v string) bool { _, ok := parse(v); return ok }

func parse(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		return out, false // pre-releases and snapshots don't take part
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// programs are the names a release may give the program, best first. Releases
// still say rt, for agents that only look for that; once every agent accepts
// both, they can change to stray.
var programs = []string{"stray", "rt"}

func assetName(program string) string {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("%s_%s_%s%s", program, runtime.GOOS, runtime.GOARCH, ext)
}

// pick finds the download for this system in a release's checksums.txt.
func pick(sums []byte) (program, name, sum string) {
	listed := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 {
			listed[f[1]] = f[0]
		}
	}
	for _, p := range programs {
		if s := listed[assetName(p)]; s != "" {
			return p, assetName(p), s
		}
	}
	return "", "", ""
}

// Apply downloads release tag, verifies it, and replaces the binary at exe.
func Apply(ctx context.Context, tag, exe string) error {
	dir := filepath.Dir(exe)
	if err := Writable(dir); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			how := "with sudo"
			if runtime.GOOS == "windows" {
				how = `in a terminal opened with "Run as administrator"`
			}
			return fmt.Errorf("can't replace %s: this user may not change files in %s; run stray update %s, or if a package manager installed Stray, update it there", exe, dir, how)
		}
		return fmt.Errorf("can't replace %s (%v); if a package manager installed Stray, update it there", exe, err)
	}
	base := BaseURL + "/" + repo() + "/releases/download/" + tag + "/"
	sums, err := get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return fmt.Errorf("checksums: %w", err)
	}
	program, name, want := pick(sums)
	if want == "" {
		return fmt.Errorf("release %s has no build for %s/%s", tag, runtime.GOOS, runtime.GOARCH)
	}
	archive, err := get(ctx, base+name, 100<<20)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("checksum mismatch for %s: refusing to install", name)
	}
	bin, err := extract(archive, name, program)
	if err != nil {
		return err
	}
	return replace(exe, bin)
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "stray/"+version.Version)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// extract returns the program from the archive called name.
func extract(archive []byte, name, program string) ([]byte, error) {
	want := program
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) == want {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, 200<<20))
			}
		}
		return nil, fmt.Errorf("%s not in archive", want)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("%s not in archive", want)
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == want {
			return io.ReadAll(io.LimitReader(tr, 200<<20))
		}
	}
}

// Writable reports whether this user may change files in dir.
func Writable(dir string) error {
	f, err := os.CreateTemp(dir, ".rt-update-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

// replace swaps in the new binary atomically. A running executable can be
// renamed (but not overwritten) on Windows, so the old one is moved aside
// first and cleaned up on the next start (Cleanup).
func replace(exe string, bin []byte) error {
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		old := exe + ".old"
		_ = os.Remove(old)
		if err := os.Rename(exe, old); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, exe); err != nil {
			_ = os.Rename(old, exe)
			return err
		}
		return nil
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Cleanup removes leftovers of a previous Windows update.
func Cleanup(exe string) { _ = os.Remove(exe + ".old") }

// Executable is the real path of the running binary.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}
