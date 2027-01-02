package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		tag, cur string
		want     bool
	}{
		{"v0.2.0", "0.1.9", true},
		{"v0.2.0", "0.2.0", false},
		{"v0.10.0", "0.9.0", true},
		{"v1.0.0", "dev", true},
		{"v0.1.0", "1.0.0", false},
		{"v1.0.0-rc1", "0.9.0", false},
		{"garbage", "0.1.0", false},
	}
	for _, c := range cases {
		if got := Newer(c.tag, c.cur); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.tag, c.cur, got)
		}
	}
}

// fakeRelease serves a release whose files are named after program.
func fakeRelease(t *testing.T, program string, payload []byte, corrupt bool) *httptest.Server {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	name := program
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	tw.Write([]byte("hi"))
	tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(payload)), Typeflag: tar.TypeReg})
	tw.Write(payload)
	tw.Close()
	gz.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	if corrupt {
		sum[0] ^= 0xff
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/o/r/releases/tag/v9.9.9", http.StatusFound)
	})
	mux.HandleFunc("/o/r/releases/download/v9.9.9/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n%s  other.tar.gz\n", hex.EncodeToString(sum[:]), assetName(program), "00")
	})
	mux.HandleFunc("/o/r/releases/download/v9.9.9/"+assetName(program), func(w http.ResponseWriter, r *http.Request) { w.Write(archive) })
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestApply(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("archive format differs")
	}
	for _, program := range programs {
		t.Run(program, func(t *testing.T) { testApply(t, program) })
	}
}

func testApply(t *testing.T, program string) {
	ts := fakeRelease(t, program, []byte("#!/bin/sh\necho new\n"), false)
	BaseURL, Repo = ts.URL, "o/r"
	ctx := context.Background()
	tag, err := Latest(ctx)
	if err != nil || tag != "v9.9.9" {
		t.Fatalf("Latest: %q %v", tag, err)
	}
	exe := filepath.Join(t.TempDir(), "rt")
	os.WriteFile(exe, []byte("old"), 0o755)
	if err := Apply(ctx, tag, exe); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(exe)
	if string(b) != "#!/bin/sh\necho new\n" {
		t.Fatalf("binary not replaced: %q", b)
	}
	if fi, _ := os.Stat(exe); fi.Mode()&0o111 == 0 {
		t.Error("new binary not executable")
	}

	// A bad checksum must leave the old binary alone.
	ts2 := fakeRelease(t, program, []byte("evil"), true)
	BaseURL = ts2.URL
	os.WriteFile(exe, []byte("old"), 0o755)
	if err := Apply(ctx, tag, exe); err == nil {
		t.Fatal("corrupt download accepted")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatalf("binary changed despite checksum failure: %q", b)
	}
}

func TestPick(t *testing.T) {
	stray, rt := "aa  "+assetName("stray")+"\n", "bb  "+assetName("rt")+"\n"
	server := "cc  strayd_linux_amd64.tar.gz\n"
	for _, c := range []struct{ sums, program, sum string }{
		{server + rt, "rt", "bb"},
		{server + stray, "stray", "aa"},
		{rt + stray, "stray", "aa"},
		{server, "", ""},
	} {
		if program, _, sum := pick([]byte(c.sums)); program != c.program || sum != c.sum {
			t.Errorf("pick(%q) = %q %q", c.sums, program, sum)
		}
	}
}

func TestNoRelease(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	defer ts.Close()
	BaseURL, Repo = ts.URL, "o/r"
	if _, err := Latest(context.Background()); err != ErrNoRelease {
		t.Fatalf("got %v", err)
	}
}
