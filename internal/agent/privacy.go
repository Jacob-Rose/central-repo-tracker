package agent

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// DefaultDeny lists paths whose names never leave the machine, at any privacy
// level. They are only counted (Counts.Redacted). Patterns without a "/" match
// the base name; patterns with one match the whole repo-relative path.
var DefaultDeny = []string{
	".env", ".env.*", "*.env",
	"*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*",
	"secrets.*", "*.secret", "*.secrets", "credentials*", "*credentials.json",
	".npmrc", ".pypirc", ".netrc", ".git-credentials", ".htpasswd",
	"*.tfstate", "*.tfvars",
}

type Privacy struct {
	Deny    []string
	HashKey []byte // when set, file paths are replaced by an HMAC
}

func (p Privacy) Denied(repoPath string) bool {
	base := path.Base(repoPath)
	for _, pat := range p.Deny {
		target := base
		if strings.Contains(pat, "/") {
			target = repoPath
		}
		if ok, _ := path.Match(pat, target); ok {
			return true
		}
	}
	return false
}

// MaskPath returns the path as it may be sent: hashed when a key is set.
func (p Privacy) MaskPath(repoPath string) string {
	if len(p.HashKey) == 0 {
		return repoPath
	}
	m := hmac.New(sha256.New, p.HashKey)
	m.Write([]byte(repoPath))
	return "h:" + hex.EncodeToString(m.Sum(nil))[:32]
}

// LevelFor resolves the privacy level for a checkout path: the root's level,
// lowered (never raised) by the most specific override covering the path.
func LevelFor(checkoutPath string, root Root, overrides map[string]proto.PrivacyLevel) proto.PrivacyLevel {
	level := root.Privacy
	best := ""
	for p := range overrides {
		if (checkoutPath == p || strings.HasPrefix(checkoutPath, strings.TrimSuffix(p, string(filepath.Separator))+string(filepath.Separator))) && len(p) > len(best) {
			best = p
		}
	}
	if best != "" {
		// An explicit override set by the user on this machine may raise or lower.
		level = overrides[best]
	}
	return level
}
