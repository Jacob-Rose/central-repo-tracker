package server

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
)

// Who a request comes from. Behind a reverse proxy or Tailscale Funnel the
// connection is the proxy's, so sign-in throttling would count everyone on
// the internet as one client, and the audit log would name the proxy. The
// address in X-Forwarded-For is used instead, but only when the connection
// comes from a trusted proxy: anyone can send the header.

// ParseProxies reads a list of addresses and CIDR ranges (STRAY_TRUSTED_PROXIES).
func ParseProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(f)
		if err != nil {
			a, aerr := netip.ParseAddr(f)
			if aerr != nil {
				return nil, fmt.Errorf("%q is not an address or a range like 172.18.0.0/16", f)
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// DefaultGateway is this machine's IPv4 gateway. In a container that is the
// host, where connections to the published port from a proxy on the host come
// from. The zero Addr if there is none, or not on Linux.
func DefaultGateway() netip.Addr {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return netip.Addr{}
	}
	defer f.Close()
	return gatewayFrom(f)
}

func gatewayFrom(r io.Reader) netip.Addr {
	for sc := bufio.NewScanner(r); sc.Scan(); {
		f := strings.Fields(sc.Text()) // Iface Destination Gateway …
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			continue
		}
		var a [4]byte // printed as a little-endian number
		binary.BigEndian.PutUint32(a[:], binary.LittleEndian.Uint32(b))
		if ip := netip.AddrFrom4(a); !ip.IsUnspecified() {
			return ip
		}
	}
	return netip.Addr{}
}

// realAddr replaces the request's RemoteAddr with the address a trusted
// proxy got it from.
func (s *Server) realAddr(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer, err := netip.ParseAddr(clientIP(r)); err == nil && s.trustedProxy(peer.Unmap()) {
			// The last entry is what that proxy saw; the ones before it are
			// whatever the client sent.
			list := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
			if a, err := netip.ParseAddr(strings.TrimSpace(list[len(list)-1])); err == nil {
				r.RemoteAddr = net.JoinHostPort(a.Unmap().WithZone("").String(), "0")
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) trustedProxy(a netip.Addr) bool {
	return a.IsLoopback() || slices.ContainsFunc(s.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(a) })
}

func clientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// throttleAddr is the address failed sign-ins are counted under. One IPv6
// customer has at least a /64 to pick addresses from, so that counts as one.
func throttleAddr(r *http.Request) string {
	ip := clientIP(r)
	if a, err := netip.ParseAddr(ip); err == nil && a.Is6() && !a.Is4In6() {
		if p, err := a.WithZone("").Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip
}
