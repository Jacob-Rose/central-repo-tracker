package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Manual control over what counts as one project. Linking merges two repos
// (and forgets any earlier split between them); splitting moves one remote
// URL into its own repo and remembers that, so automatic matching (shared
// remotes, root commit + name, mirrors) never joins them again.

type linkOption struct {
	ID      int64
	Name    string
	Suggest bool // same name
}

func (s *Server) repoIdentities(ctx context.Context, id int64) []string {
	rows, err := s.DB.QueryContext(ctx, `SELECT value FROM repo_identities WHERE kind = 'remote_url' AND repo_id = ? ORDER BY value`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		_ = rows.Scan(&v)
		out = append(out, v)
	}
	return out
}

func (s *Server) linkOptions(ctx context.Context, repo *Repo) []linkOption {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name FROM repos WHERE id != ? ORDER BY lower(name)`, repo.ID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []linkOption
	for rows.Next() {
		var o linkOption
		_ = rows.Scan(&o.ID, &o.Name)
		o.Suggest = strings.EqualFold(o.Name, repo.Name)
		out = append(out, o)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Suggest && !out[j].Suggest })
	return out
}

func (s *Server) linkRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	other, _ := strconv.ParseInt(r.FormValue("other"), 10, 64)
	if other == 0 || other == id {
		http.Redirect(w, r, "/repos/"+itoa(id), http.StatusSeeOther)
		return
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM repo_separations WHERE
			(a IN (SELECT value FROM repo_identities WHERE repo_id = ?) AND b IN (SELECT value FROM repo_identities WHERE repo_id = ?)) OR
			(a IN (SELECT value FROM repo_identities WHERE repo_id = ?) AND b IN (SELECT value FROM repo_identities WHERE repo_id = ?))`,
			id, other, other, id); err != nil {
			return err
		}
		return mergeRepos(ctx, tx, id, []int64{other})
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	s.Hub.NotifyUI()
	http.Redirect(w, r, "/repos/"+itoa(id)+"?flash=Linked", http.StatusSeeOther)
}

func (s *Server) splitRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	url := r.FormValue("url")
	var newID int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var owner int64
		if err := tx.QueryRowContext(ctx, `SELECT repo_id FROM repo_identities WHERE kind = 'remote_url' AND value = ?`, url).Scan(&owner); err != nil || owner != id {
			return errBadSplit
		}
		var rest []string
		rows, err := tx.QueryContext(ctx, `SELECT value FROM repo_identities WHERE kind = 'remote_url' AND repo_id = ? AND value != ?`, id, url)
		if err != nil {
			return err
		}
		for rows.Next() {
			var v string
			_ = rows.Scan(&v)
			rest = append(rest, v)
		}
		rows.Close()
		if len(rest) == 0 {
			return errBadSplit
		}
		if newID, err = createRepo(ctx, tx, repoName(url, url)); err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE repo_identities SET repo_id = ? WHERE kind = 'remote_url' AND value = ?`,
			`UPDATE forge_repos SET repo_id = ? WHERE norm_url = ?`,
			`UPDATE ci_status SET repo_id = ? WHERE norm_url = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, newID, url); err != nil {
				return err
			}
		}
		for _, o := range rest {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repo_separations (a, b) VALUES (?, ?), (?, ?)`, url, o, o, url); err != nil {
				return err
			}
		}
		// Checkouts whose remotes are only the split-off URL move with it.
		crow, err := tx.QueryContext(ctx, `SELECT id, state FROM checkouts WHERE repo_id = ?`, id)
		if err != nil {
			return err
		}
		var move []int64
		for crow.Next() {
			var cid int64
			var state string
			_ = crow.Scan(&cid, &state)
			var snap proto.Snapshot
			_ = json.Unmarshal([]byte(state), &snap)
			only := len(snap.RepoHints.Remotes) > 0
			for _, rm := range snap.RepoHints.Remotes {
				if rm.URL != url {
					only = false
				}
			}
			if only {
				move = append(move, cid)
			}
		}
		crow.Close()
		for _, cid := range move {
			if _, err := tx.ExecContext(ctx, `UPDATE checkouts SET repo_id = ? WHERE id = ?`, newID, cid); err != nil {
				return err
			}
		}
		return nil
	})
	if err == errBadSplit {
		http.Redirect(w, r, "/repos/"+itoa(id)+"?flash=Nothing+to+split", http.StatusSeeOther)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	s.Hub.NotifyUI()
	http.Redirect(w, r, "/repos/"+itoa(newID)+"?flash=Split+off", http.StatusSeeOther)
}

type splitError struct{}

func (splitError) Error() string { return "bad split" }

var errBadSplit error = splitError{}

func (s *Server) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
