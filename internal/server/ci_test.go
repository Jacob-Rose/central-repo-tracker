package server

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestCIReports(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	post := func(tok, body string) int {
		req, _ := http.NewRequest("POST", h.http.URL+"/v1/ci", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	fail := `{"repository":"https://git.home.lan/me/svc.git","branch":"refs/heads/main","sha":"abc","workflow":"tests","status":"failure","url":"https://git.home.lan/me/svc/actions/runs/1"}`
	if c := post("x", fail); c != 401 {
		t.Fatalf("no token configured: %d", c)
	}
	setSetting(ctx, h.srv.DB, "ci_token", "tok")
	if c := post("wrong", fail); c != 401 {
		t.Fatalf("wrong token: %d", c)
	}
	if c := post("tok", `{"repository":"x","status":"meh"}`); c != 400 {
		t.Fatalf("bad report: %d", c)
	}
	if c := post("tok", fail); c != 200 {
		t.Fatalf("report: %d", c)
	}
	if n := h.count(`SELECT COUNT(*) FROM repos WHERE name = 'svc'`); n != 1 {
		t.Fatal("subscribed repo not created")
	}
	h.srv.runRules(ctx)
	if n := h.count(`SELECT COUNT(*) FROM attention_items WHERE rule = 'ci_failing' AND resolved_at IS NULL`); n != 1 {
		t.Fatalf("ci_failing items: %d", n)
	}
	var id int64
	h.srv.DB.QueryRow(`SELECT id FROM repos WHERE name = 'svc'`).Scan(&id)
	page := h.get(h.login(), "/repos/"+itoa(id))
	if !strings.Contains(page, "tests") || !strings.Contains(page, "failure") {
		t.Error("repo page lacks CI status")
	}
	// Fixed: the item resolves.
	post("tok", strings.Replace(strings.Replace(fail, "failure", "success", 1), "abc", "def", 1))
	h.srv.runRules(ctx)
	if n := h.count(`SELECT COUNT(*) FROM attention_items WHERE rule = 'ci_failing' AND resolved_at IS NULL`); n != 0 {
		t.Fatalf("ci_failing not resolved: %d", n)
	}
}
