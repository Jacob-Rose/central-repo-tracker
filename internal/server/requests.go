package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Requests to make a personal repo the organization's: someone who has it
// asks, someone with PermRepos answers on /admin.

type repoRequest struct {
	ID         int64
	Repo, Slug string
	Who, Note  string
	At         int64
	Others     string // who else has copies, which approving would share
}

// openRequests counts repos waiting for an answer.
func (s *Server) openRequests(ctx context.Context) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT q.repo_id) FROM repo_requests q JOIN repos ON repos.id = q.repo_id
		WHERE q.decided_at IS NULL AND repos.org = 0`).Scan(&n)
	return n
}

func (s *Server) listRequests(ctx context.Context) ([]repoRequest, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT q.id, `+repoLabelSQL+`, repos.slug, u.username, q.note, q.created_at,
			COALESCE((SELECT group_concat(name, ', ') FROM (SELECT DISTINCT o.username AS name FROM checkouts c
				JOIN devices d ON d.id = c.device_id AND d.revoked_at IS NULL JOIN users o ON o.id = d.user_id
				WHERE c.repo_id = q.repo_id AND c.status != 'deleted' AND o.id != q.user_id ORDER BY 1)), '')
		FROM repo_requests q JOIN repos ON repos.id = q.repo_id JOIN users u ON u.id = q.user_id
		WHERE q.decided_at IS NULL AND repos.org = 0 ORDER BY q.created_at, q.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []repoRequest
	for rows.Next() {
		var q repoRequest
		if err := rows.Scan(&q.ID, &q.Repo, &q.Slug, &q.Who, &q.Note, &q.At, &q.Others); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// requestRepo asks for the repo to become the organization's, or takes that
// back (cancel=1).
func (s *Server) requestRepo(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	me := viewer(ctx)
	shares, err := s.repoShares(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(shares) == 0 || !shares[0].Mine {
		http.Error(w, "Only someone who has the repo can ask.", http.StatusForbidden)
		return
	}
	x := shares[0]
	flash := "Asked. An admin will answer."
	switch {
	case r.FormValue("cancel") == "1":
		flash = "Request withdrawn."
		_, err = s.DB.ExecContext(ctx, `DELETE FROM repo_requests WHERE repo_id = ? AND user_id = ? AND decided_at IS NULL`, id, me.ID)
	case x.Org:
		flash = "It is the organization's already."
	case x.Request == "pending":
		flash = "You already asked; an admin will answer."
	default:
		note := strings.TrimSpace(r.FormValue("note"))
		if rs := []rune(note); len(rs) > 300 {
			note = string(rs[:300])
		}
		if _, err = s.DB.ExecContext(ctx, `INSERT INTO repo_requests (repo_id, user_id, note, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(repo_id, user_id) DO UPDATE SET note = excluded.note, created_at = excluded.created_at,
				decided_at = NULL, approved = 0`, id, me.ID, note, time.Now().Unix()); err == nil {
			s.audit(r, me.ID, "repo.request", x.Name, note)
			s.notifyRequest(ctx, me, x.Name, note)
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Hub.NotifyUI()
	http.Redirect(w, r, "/repos/"+url.PathEscape(x.Slug)+"?flash="+url.QueryEscape(flash)+"#people", http.StatusSeeOther)
}

// notifyRequest tells those who can answer, if they set up ntfy.
func (s *Server) notifyRequest(ctx context.Context, from *User, repo, note string) {
	if s.Offline {
		return
	}
	us, err := s.listUsers(ctx)
	if err != nil {
		return
	}
	for _, u := range us {
		if topic := s.userSetting(ctx, u.ID, "ntfy_url"); topic != "" && u.Can(PermRepos) && u.DisabledAt == 0 {
			s.push(ctx, topic, "info", "/admin#requests", []Item{{Severity: "info",
				Title: from.Label() + " asks to share " + repo + " with the organization", Detail: note}})
		}
	}
}

// answerRequest approves (approve=1) or declines a request. Approving
// answers everyone who asked for the same repo.
func (s *Server) answerRequest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := viewer(ctx)
	approve := r.FormValue("approve") == "1"
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer tx.Rollback()
	var repoID int64
	var name, who string
	err = tx.QueryRowContext(ctx, `SELECT q.repo_id, `+repoLabelSQL+`, u.username FROM repo_requests q JOIN repos ON repos.id = q.repo_id
		JOIN users u ON u.id = q.user_id WHERE q.id = ? AND q.decided_at IS NULL`, r.PathValue("id")).Scan(&repoID, &name, &who)
	if err == sql.ErrNoRows { // withdrawn, or another admin was faster
		http.Redirect(w, r, "/admin?flash="+url.QueryEscape("That request was already answered or withdrawn.")+"#requests", http.StatusSeeOther)
		return
	}
	if err == nil {
		if approve {
			err = setRepoOrg(ctx, tx, repoID, true)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE repo_requests SET decided_at = ?, approved = 0 WHERE id = ?`, time.Now().Unix(), r.PathValue("id"))
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	action, flash := "repo.decline", name+" stays personal."
	if approve {
		action, flash = "repo.approve", name+" is the organization's now."
	}
	s.audit(r, me.ID, action, name, "asked by "+who)
	s.Hub.NotifyUI()
	http.Redirect(w, r, "/admin?flash="+url.QueryEscape(flash)+"#requests", http.StatusSeeOther)
}

// setRepoOrg makes a repo the organization's, which answers any requests for
// it, or personal.
func setRepoOrg(ctx context.Context, tx *sql.Tx, repoID int64, org bool) error {
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET org = ? WHERE id = ?`, boolInt(org), repoID); err != nil || !org {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE repo_requests SET decided_at = ?, approved = 1 WHERE repo_id = ? AND decided_at IS NULL`, time.Now().Unix(), repoID)
	return err
}
