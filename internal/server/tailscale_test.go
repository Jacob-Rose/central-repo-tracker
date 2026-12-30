package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func fakeTailscaled(t *testing.T, body string) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "ts.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/status" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestTailscaleHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct{ name, body, want string }{
		{"magicdns", `{"BackendState":"Running","Self":{"DNSName":"nas.tail1234.ts.net.","TailscaleIPs":["100.64.1.2","fd7a::1"]}}`, "nas.tail1234.ts.net"},
		{"ip only", `{"BackendState":"Running","Self":{"DNSName":"","TailscaleIPs":["fd7a::1","100.64.1.2"]}}`, "100.64.1.2"},
		{"stopped", `{"BackendState":"Stopped","Self":{"DNSName":"nas.tail1234.ts.net."}}`, ""},
	} {
		ts := &tailscale{socket: fakeTailscaled(t, tc.body)}
		if got := ts.Host(ctx); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := (&tailscale{socket: filepath.Join(t.TempDir(), "missing")}).Host(ctx); got != "" {
		t.Errorf("missing socket: got %q", got)
	}
}

func TestEnrollServerURL(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.srv
	sock := fakeTailscaled(t, `{"BackendState":"Running","Self":{"DNSName":"nas.tail1234.ts.net."}}`)
	req := func() *http.Request { return httptest.NewRequest("GET", "http://192.168.1.5:8081/devices", nil) }

	s.TailscaleSocket = filepath.Join(t.TempDir(), "missing")
	if u, via := s.enrollServerURL(req()); u != "http://192.168.1.5:8081" || via != "" {
		t.Errorf("no tailscale: %q %q", u, via)
	}

	s.tsClient = &tailscale{socket: sock}
	if u, via := s.enrollServerURL(req()); u != "http://nas.tail1234.ts.net:8081" || via != "Tailscale" {
		t.Errorf("tailscale: %q %q", u, via)
	}
	s.HostPort = "8080"
	if u, _ := s.enrollServerURL(req()); u != "http://nas.tail1234.ts.net:8080" {
		t.Errorf("host port: %q", u)
	}

	if _, err := s.DB.Exec(`INSERT INTO settings (k, v) VALUES ('public_url', 'https://repos.example.lan/')`); err != nil {
		t.Fatal(err)
	}
	if u, via := s.enrollServerURL(req()); u != "https://repos.example.lan" || via != "public URL setting" {
		t.Errorf("public url: %q %q", u, via)
	}
}
