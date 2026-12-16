package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/gitx"
)

// Subscriptions: a repo can report its CI results here from a workflow step
// (see action.yml at the repo root). It also makes the repo show up even if
// it's never been cloned on a tracked device or isn't on a connected forge.

type CIStatus struct {
	Branch, Workflow, SHA, Status, URL string
	At                                 int64
}

type ciReport struct {
	Repository string `json:"repository"` // clone or web URL
	Branch     string `json:"branch"`
	SHA        string `json:"sha"`
	Workflow   string `json:"workflow"`
	Status     string `json:"status"`
	URL        string `json:"url"`
}

var ciStatuses = map[string]string{
	"success": "success", "failure": "failure", "cancelled": "cancelled", "running": "running",
	"failed": "failure", "error": "failure", "canceled": "cancelled", "skipped": "cancelled", "pending": "running",
}

func (s *Server) handleCI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	want := s.setting(ctx, "ci_token")
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if want == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(want)) != 1 {
		httpError(w, http.StatusUnauthorized, "bad or missing CI token (Settings → CI token)")
		return
	}
	var rep ciReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&rep); err != nil {
		httpError(w, http.StatusBadRequest, "bad json")
		return
	}
	norm := gitx.NormalizeRemote(rep.Repository, nil)
	status := ciStatuses[strings.ToLower(rep.Status)]
	branch := strings.TrimPrefix(rep.Branch, "refs/heads/")
	if norm == "" || branch == "" || status == "" {
		httpError(w, http.StatusBadRequest, "need repository, branch and status (success|failure|cancelled|running)")
		return
	}
	if rep.URL != "" && !strings.HasPrefix(rep.URL, "https://") && !strings.HasPrefix(rep.URL, "http://") {
		rep.URL = ""
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		httpError(w, 500, "db")
		return
	}
	defer tx.Rollback()
	repoID, err := s.repoForURLs(ctx, tx, []string{norm}, nameFromFull(norm), "")
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO ci_status (repo_id, norm_url, branch, workflow, sha, status, url, at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(norm_url, branch, workflow) DO UPDATE SET repo_id = excluded.repo_id, sha = excluded.sha,
				status = excluded.status, url = excluded.url, at = excluded.at`,
			repoID, norm, branch, rep.Workflow, rep.SHA, status, rep.URL, time.Now().Unix())
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		s.Log.Error("ci", "err", err)
		httpError(w, 500, "db")
		return
	}
	s.Hub.NotifyUI()
	s.Changed()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"repo_id":%d}`+"\n", repoID)
}

func (s *Server) repoCI(ctx context.Context, repoID int64) ([]CIStatus, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT branch, workflow, sha, status, url, at FROM ci_status
		WHERE repo_id = ? ORDER BY at DESC LIMIT 20`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CIStatus
	for rows.Next() {
		var c CIStatus
		if err := rows.Scan(&c.Branch, &c.Workflow, &c.SHA, &c.Status, &c.URL, &c.At); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ciRules: a failing run on a repo's default branch is worth a look.
func (s *Server) ciRules(ctx context.Context, names map[int64]string) []Item {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.repo_id, c.branch, c.workflow, c.sha, c.url,
			COALESCE((SELECT default_branch FROM forge_repos f WHERE f.repo_id = c.repo_id AND default_branch != '' LIMIT 1), '')
		FROM ci_status c WHERE c.status = 'failure' AND c.repo_id IS NOT NULL`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var items []Item
	for rows.Next() {
		var repoID int64
		var branch, wf, sha, url, def string
		_ = rows.Scan(&repoID, &branch, &wf, &sha, &url, &def)
		if def != "" && branch != def || def == "" && branch != "main" && branch != "master" {
			continue
		}
		title := fmt.Sprintf("CI failing on %s/%s", names[repoID], branch)
		if wf != "" {
			title += " (" + wf + ")"
		}
		items = append(items, Item{
			Rule: "ci_failing", Subject: fmt.Sprintf("ci:%d:%s:%s", repoID, branch, wf), RepoID: repoID,
			Severity: "warn", Title: title, Detail: url, Fingerprint: sha,
		})
	}
	return items
}
