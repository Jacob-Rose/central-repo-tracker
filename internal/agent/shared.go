package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// SharedKey identifies a checkout on a marked drive (see EnsureVolume) the
// same way from every system that uses the drive, so the server can tell that
// a dual boot's two reports are about one folder. It's a hash of the drive's
// random ID and the path on it, and reveals neither. "" when the path isn't
// on a marked drive.
func SharedKey(path string) string { return sharedKeyAt(mountPoint(path), path) }

func sharedKeyAt(mount, path string) string {
	if mount == "" {
		return ""
	}
	var v volumeFile
	b, err := os.ReadFile(filepath.Join(mount, volumeMarker))
	if err != nil || json.Unmarshal(b, &v) != nil || v.UUID == "" {
		return ""
	}
	rel, err := filepath.Rel(realPath(mount), realPath(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	sum := sha256.Sum256([]byte(v.UUID + "\x00" + filepath.ToSlash(rel)))
	return hex.EncodeToString(sum[:16])
}

// goneFromDrive reports whether a checkout last reported with a shared key is
// gone from a drive that is here now, rather than out of this system's reach.
func goneFromDrive(row CheckoutRow) bool {
	if _, err := os.Lstat(row.Path); !os.IsNotExist(err) || row.LastSnapshot == "" {
		return false
	}
	var last struct {
		SharedKey string `json:"shared_key"`
	}
	return json.Unmarshal([]byte(row.LastSnapshot), &last) == nil && last.SharedKey != "" &&
		sharedKey(row.Path) == last.SharedKey
}

// sharedKey is SharedKey, replaceable in tests (which have no drives).
var sharedKey = SharedKey

// SharedKeysForTest treats dir as a marked drive until the returned function
// is called.
func SharedKeysForTest(dir string) (restore func()) {
	sharedKey = func(p string) string { return sharedKeyAt(dir, p) }
	return func() { sharedKey = SharedKey }
}
