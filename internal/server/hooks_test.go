package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWebhooks(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ff := newFakeForge(t)
	ctx := context.Background()
	ff.branches["main"] = "aaa"
	gh := h.addForge(t, "github", ff.ts.URL, "gh-token")
	h.srv.syncAccountLogged(ctx, gh)

	body := []byte(`{"ref":"refs/heads/feature","after":"bbb","repository":{"full_name":"me/proj","html_url":"https://github.example/me/proj"}}`)
	post := func(kind, event string, body []byte, sig string, gitea bool) int {
		req, _ := http.NewRequest("POST", h.http.URL+"/hooks/"+kind, bytes.NewReader(body))
		if gitea {
			req.Header.Set("X-Gitea-Event", event)
			req.Header.Set("X-Gitea-Signature", sig)
		} else {
			req.Header.Set("X-GitHub-Event", event)
			req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	sign := func(b []byte) string {
		m := hmac.New(sha256.New, []byte("s3cret"))
		m.Write(b)
		return hex.EncodeToString(m.Sum(nil))
	}

	if c := post("github", "push", body, sign(body), false); c != 403 {
		t.Fatalf("no secret configured: got %d, want 403", c)
	}
	setSetting(ctx, h.srv.DB, "webhook_secret", "s3cret")
	if c := post("github", "push", body, "00", false); c != 401 {
		t.Fatalf("bad signature: got %d", c)
	}
	if c := post("github", "push", body, sign(body), false); c != 204 {
		t.Fatalf("push: got %d", c)
	}
	branch := func(name string) string {
		var oid string
		h.srv.DB.QueryRow(`SELECT oid FROM forge_branches fb JOIN forge_repos fr ON fr.id = fb.forge_repo_id
			WHERE fr.full_name = 'me/proj' AND fb.name = ?`, name).Scan(&oid)
		return oid
	}
	if got := branch("feature"); got != "bbb" {
		t.Fatalf("feature branch oid %q", got)
	}
	// Gitea-style delete event.
	del := []byte(`{"ref":"feature","ref_type":"branch","repository":{"full_name":"me/proj","html_url":"https://github.example/me/proj"}}`)
	if c := post("gitea", "delete", del, sign(del), true); c != 204 {
		t.Fatalf("delete: got %d", c)
	}
	if got := branch("feature"); got != "" {
		t.Fatalf("feature should be gone, got %q", got)
	}
	// Unknown repo: accepted, ignored.
	unk := []byte(`{"ref":"refs/heads/x","after":"ccc","repository":{"html_url":"https://elsewhere/a/b"}}`)
	if c := post("github", "push", unk, sign(unk), false); c != 202 {
		t.Fatalf("unknown repo: got %d", c)
	}
	if c := post("github", "ping", []byte(`{}`), sign([]byte(`{}`)), false); c != 204 {
		t.Fatalf("ping: got %d", c)
	}
}

func TestNtfy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	got := make(chan *http.Request, 4)
	bodies := make(chan string, 4)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r
		bodies <- string(b)
	}))
	defer ts.Close()

	items := []Item{
		{Rule: "a", Severity: "warn", Title: "minor", UserID: 1},
		{Rule: "b", Severity: "alert", Title: "Uncommitted work on laptop", Detail: "3 files, 15 days", UserID: 1},
	}
	h.srv.notify(ctx, items) // not configured: nothing
	setUserSetting(ctx, h.srv.DB, 1, "ntfy_url", ts.URL+"/topic")
	h.srv.notify(ctx, items)
	select {
	case r := <-got:
		if r.Header.Get("Title") != "Uncommitted work on laptop" || r.Header.Get("Priority") != "high" {
			t.Errorf("headers %v", r.Header)
		}
		if b := <-bodies; b != "3 files, 15 days" {
			t.Errorf("body %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	setUserSetting(ctx, h.srv.DB, 1, "notify_min", "warn")
	h.srv.notify(ctx, items)
	select {
	case r := <-got:
		if r.Header.Get("Title") != "2 new things need attention" {
			t.Errorf("summary title %q", r.Header.Get("Title"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no summary notification")
	}
}
