package gitx

import (
	"bytes"
	"context"
	"net/url"
	"os/exec"
	"strings"
	"sync"
)

type Remote struct {
	Name string
	URL  string // raw
}

// ListRemotes returns configured remotes and their (first) URLs.
func ListRemotes(ctx context.Context, dir string) ([]Remote, error) {
	out, err := Run(ctx, dir, "config", "-z", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		if ExitCode(err) == 1 { // no matches
			return nil, nil
		}
		return nil, err
	}
	seen := map[string]bool{}
	var rs []Remote
	for _, rec := range bytes.Split(out, []byte{0}) {
		key, val, ok := strings.Cut(string(rec), "\n")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		if seen[name] {
			continue
		}
		seen[name] = true
		rs = append(rs, Remote{Name: name, URL: val})
	}
	return rs, nil
}

// HostResolver maps an SSH host alias to its real hostname (e.g. via ssh -G).
type HostResolver func(alias string) string

// NormalizeRemote turns any git remote URL into "host/owner/name" (lowercase
// host, no scheme, user, port or .git suffix) so the same repo matches across
// https/ssh and across machines. Local paths return "".
func NormalizeRemote(raw string, resolve HostResolver) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var host, path string
	isSSH := false
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		if u.Scheme == "file" {
			return ""
		}
		isSSH = u.Scheme == "ssh" || u.Scheme == "git+ssh"
		host, path = u.Hostname(), u.Path
	case strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, ".") || strings.HasPrefix(raw, "~"):
		return "" // local path
	default:
		// scp-like: [user@]host:path
		hp, p, ok := strings.Cut(raw, ":")
		if !ok || strings.Contains(hp, "/") {
			return ""
		}
		if i := strings.LastIndex(hp, "@"); i >= 0 {
			hp = hp[i+1:]
		}
		isSSH = true
		host, path = hp, p
	}
	if isSSH && resolve != nil {
		if real := resolve(host); real != "" {
			host = real
		}
	}
	host = strings.ToLower(host)
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimSuffix(path, "/")
	if host == "" || path == "" {
		return ""
	}
	return host + "/" + path
}

// SSHConfigResolver resolves aliases with `ssh -G`, cached for the process
// lifetime. Returns "" (no change) if ssh is unavailable.
func SSHConfigResolver() HostResolver {
	var mu sync.Mutex
	cache := map[string]string{}
	return func(alias string) string {
		mu.Lock()
		defer mu.Unlock()
		if v, ok := cache[alias]; ok {
			return v
		}
		out, err := exec.Command("ssh", "-G", alias).Output()
		real := ""
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if h, ok := strings.CutPrefix(line, "hostname "); ok {
					real = strings.TrimSpace(h)
					break
				}
			}
		}
		cache[alias] = real
		return real
	}
}
