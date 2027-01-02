package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultTailscaleSocket is where strayd looks for tailscaled's LocalAPI socket
// (bind-mounted from the host, see docs/synology.md).
const DefaultTailscaleSocket = "/var/run/tailscale/tailscaled.sock"

// tailscale asks the host's tailscaled (over its LocalAPI unix socket) for
// this machine's tailnet name, so the enroll command can use an address that
// works from anywhere instead of whatever LAN address the browser used.
// It only ever reads /localapi/v0/status.
type tailscale struct {
	socket string

	mu      sync.Mutex
	host    string
	checked time.Time
}

const (
	tsCacheOK   = 5 * time.Minute
	tsCacheMiss = 30 * time.Second
)

// Host returns the tailnet name (or IP when MagicDNS is off), or "" when
// there's no socket or Tailscale isn't running. Results are cached briefly.
func (t *tailscale) Host(ctx context.Context) string {
	if t == nil || t.socket == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ttl := tsCacheMiss
	if t.host != "" {
		ttl = tsCacheOK
	}
	if !t.checked.IsZero() && time.Since(t.checked) < ttl {
		return t.host
	}
	t.host, _ = t.lookup(ctx)
	t.checked = time.Now()
	return t.host
}

func (t *tailscale) lookup(ctx context.Context) (string, error) {
	if _, err := os.Stat(t.socket); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true, // this client is used once; don't leave its connection open
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", t.socket)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Sec-Tailscale", "localapi")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tailscale status: %s", resp.Status)
	}
	var st struct {
		BackendState string
		Self         *struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return "", err
	}
	if st.BackendState != "Running" || st.Self == nil {
		return "", fmt.Errorf("tailscale not running (%s)", st.BackendState)
	}
	if n := strings.TrimSuffix(st.Self.DNSName, "."); n != "" {
		return n, nil
	}
	for _, ip := range st.Self.TailscaleIPs {
		if !strings.Contains(ip, ":") {
			return ip, nil
		}
	}
	return "", fmt.Errorf("tailscale: no name or IPv4 address")
}

// enrollServerURL is the server address to put in the `stray enroll` command:
// the public_url setting if set, else this machine's Tailscale name, else the
// address the browser used. via says which ("" for the browser's address).
func (s *Server) enrollServerURL(r *http.Request) (u, via string) {
	ctx := r.Context()
	if p := strings.TrimRight(s.setting(ctx, "public_url"), "/"); p != "" {
		return p, "public URL setting"
	}
	if h := s.ts().Host(ctx); h != "" {
		// strayd serves plain HTTP; Tailscale encrypts the link. The port is the
		// one published on the host (STRAY_HOST_PORT), else the one in use now.
		port := s.HostPort
		if port == "" {
			if _, p, err := net.SplitHostPort(r.Host); err == nil {
				port = p
			}
		}
		if port != "" && port != "80" {
			h = net.JoinHostPort(h, port)
		}
		return "http://" + h, "Tailscale"
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host, ""
}

func (s *Server) ts() *tailscale {
	s.tsOnce.Do(func() { s.tsClient = &tailscale{socket: s.TailscaleSocket} })
	return s.tsClient
}
