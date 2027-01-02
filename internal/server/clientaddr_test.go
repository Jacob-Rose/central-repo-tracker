package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestRealAddr(t *testing.T) {
	proxies, err := ParseProxies("172.18.0.1, 10.9.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{TrustedProxies: proxies}
	for _, c := range []struct {
		peer, want string
		xff        []string
	}{
		{"172.18.0.1:999", "203.0.113.7", []string{"203.0.113.7"}},
		{"10.9.3.4:999", "203.0.113.7", []string{"203.0.113.7"}},
		{"127.0.0.1:999", "203.0.113.7", []string{"203.0.113.7"}},
		{"[::1]:999", "2001:db8::5", []string{"2001:db8::5"}},
		// What the client sent comes first and is ignored.
		{"172.18.0.1:999", "203.0.113.7", []string{"1.1.1.1, 203.0.113.7"}},
		{"172.18.0.1:999", "203.0.113.7", []string{"1.1.1.1", "203.0.113.7"}},
		// Not a trusted proxy, nothing forwarded, or nonsense.
		{"172.18.0.2:999", "172.18.0.2", []string{"203.0.113.7"}},
		{"172.18.0.1:999", "172.18.0.1", nil},
		{"172.18.0.1:999", "172.18.0.1", []string{"203.0.113.7, unknown"}},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		got := ""
		s.realAddr(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = clientIP(r) })).ServeHTTP(httptest.NewRecorder(), r)
		if got != c.want {
			t.Errorf("from %s with %q: %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
	if _, err := ParseProxies("nas.lan"); err == nil {
		t.Error("a name was accepted as a proxy address")
	}
}

func TestGatewayFrom(t *testing.T) {
	const table = "Iface\tDestination\tGateway\tFlags\n" +
		"eth0\t000012AC\t00000000\t0001\neth0\t00000000\t010012AC\t0003\n"
	if got := gatewayFrom(strings.NewReader(table)); got != netip.MustParseAddr("172.18.0.1") {
		t.Errorf("gateway %v", got)
	}
	if got := gatewayFrom(strings.NewReader("Iface\tDestination\tGateway\n")); got.IsValid() {
		t.Errorf("gateway %v from an empty table", got)
	}
}

// A stranger's wrong guesses through a proxy don't keep others out.
func TestStrangersDontLockOthersOut(t *testing.T) {
	h := newHarness(t)
	h.addUser("carol", RoleMember)
	login := func(from, name, pw string) int {
		t.Helper()
		v := url.Values{"username": {name}, "password": {pw}}
		r := httptest.NewRequest("POST", "/login", strings.NewReader(v.Encode()))
		r.RemoteAddr = "127.0.0.1:1"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-For", from)
		w := httptest.NewRecorder()
		h.http.Config.Handler.ServeHTTP(w, r)
		return w.Code
	}
	for i := range freePerIP + 1 { // without the wait after each
		r := httptest.NewRequest("POST", "/login", nil)
		r.RemoteAddr = fmt.Sprintf("[2001:db8:0:1::%x]:1", i+1)
		h.srv.logins.fail(throttleAddr(r), freePerIP)
	}
	if code := login("2001:db8:0:1::ffff", "carol", memberPW); code != http.StatusOK {
		t.Errorf("another address of the guesser's network isn't held back: %d", code)
	}
	if code := login("2001:db8:0:2::1", "carol", memberPW); code != http.StatusSeeOther {
		t.Errorf("someone else can't sign in: %d", code)
	}
	if n := h.count(`SELECT COUNT(*) FROM sessions WHERE ip = '2001:db8:0:2::1'`); n != 1 {
		t.Error("the session doesn't have the visitor's address")
	}
}
