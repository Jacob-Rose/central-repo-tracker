package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

// Forge webhooks: optional, they just make forge state fresh immediately
// instead of at the next poll. One shared secret (Settings → Webhook secret).
// Point a GitHub or Gitea/Forgejo webhook (push, create, delete, pull request and issue events,
// content type application/json) at /hooks/github or /hooks/gitea.

type hookPayload struct {
	Ref        string `json:"ref"`
	RefType    string `json:"ref_type"` // create/delete events
	After      string `json:"after"`
	Deleted    bool   `json:"deleted"`
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
		CloneURL string `json:"clone_url"`
		SSHURL   string `json:"ssh_url"`
	} `json:"repository"`
}

const zeroOID = "0000000000000000000000000000000000000000"

func (s *Server) handleHook(w http.ResponseWriter, r *http.Request) {
	secret := s.setting(r.Context(), "webhook_secret")
	if secret == "" {
		http.Error(w, "webhooks are disabled (set a webhook secret in Settings)", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if !validSignature(r, body, secret) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	if e := r.Header.Get("X-Gitea-Event"); e != "" {
		event = e
	}
	if event == "ping" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	var urls []string
	for _, u := range []string{p.Repository.HTMLURL, p.Repository.CloneURL, p.Repository.SSHURL} {
		if n := gitx.NormalizeRemote(u, nil); n != "" {
			urls = append(urls, n)
		}
	}
	n, err := s.applyHook(r, event, p, urls)
	if err != nil {
		s.Log.Error("webhook", "repo", p.Repository.FullName, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if n == 0 {
		// Not a repo we know (yet): pick it up at the next account sync.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.Hub.NotifyUI()
	s.Changed()
	w.WriteHeader(http.StatusNoContent)
}

// applyHook updates forge_branches straight from the payload (no API call).
// Returns how many forge repos matched.
func (s *Server) applyHook(r *http.Request, event string, p hookPayload, urls []string) (int, error) {
	ctx := r.Context()
	if len(urls) == 0 {
		return 0, nil
	}
	q := `SELECT id FROM forge_repos WHERE norm_url IN (?` + strings.Repeat(",?", len(urls)-1) + `)`
	args := make([]any, len(urls))
	for i, u := range urls {
		args[i] = u
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}

	if strings.HasPrefix(event, "pull_request") {
		// Reviews and requests come in many shapes; ask the forge instead.
		s.life.run(ctx, "pull request refresh", 0, func(ctx context.Context) { s.refreshPullsOf(ctx, ids) })
		return len(ids), nil
	}

	if strings.HasPrefix(event, "issue") { // comments too
		s.life.run(ctx, "issue refresh", 0, func(ctx context.Context) { s.refreshIssuesOf(ctx, ids) })
		return len(ids), nil
	}

	var branch, oid string
	del := false
	switch event {
	case "push":
		if !strings.HasPrefix(p.Ref, "refs/heads/") {
			return len(ids), nil // tags
		}
		branch, oid = strings.TrimPrefix(p.Ref, "refs/heads/"), p.After
		del = p.Deleted || oid == zeroOID
	case "delete":
		if p.RefType != "branch" {
			return len(ids), nil
		}
		branch, del = p.Ref, true
	default:
		// create events carry no SHA; the push that follows does.
		return len(ids), nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if del {
			_, err = tx.ExecContext(ctx, `DELETE FROM forge_branches WHERE forge_repo_id = ? AND name = ?`, id, branch)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO forge_branches (forge_repo_id, name, oid) VALUES (?, ?, ?)
				ON CONFLICT(forge_repo_id, name) DO UPDATE SET oid = excluded.oid`, id, branch, oid)
		}
		if err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}

func validSignature(r *http.Request, body []byte, secret string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, h := range []string{r.Header.Get("X-Hub-Signature-256"), r.Header.Get("X-Gitea-Signature"), r.Header.Get("X-Forgejo-Signature")} {
		h = strings.TrimPrefix(h, "sha256=")
		if h == "" {
			continue
		}
		got, err := hex.DecodeString(h)
		if err == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}
