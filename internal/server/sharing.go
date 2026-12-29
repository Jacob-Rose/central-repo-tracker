package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// A repo is personal, or the organization's (repos.org, set by admins). Every
// member can open an organization repo and people's copies of it are shared;
// a personal one is known only to those who have it, and their copies aren't
// shared. Each person's own choice about their copies (repo_sharing) goes
// before that. A device marked private is never shown, whatever either says.

// repoShare is what applies to one project.
type repoShare struct {
	ID     int64
	Name   string
	Slug   string
	Org    bool   // the organization's, not personal
	Choice string // the viewer's: "" (as the repo) | on | off
	Mine   bool   // the viewer has a copy
	People int    // with a copy; for admins only
	// Request is where the viewer's request to make it the organization's
	// stands: "" | pending | approved | declined.
	Request string
}

// repoShares lists the sharing of the projects the viewer has a copy of, for
// admins of every project. repoID 0: all.
func (s *Server) repoShares(ctx context.Context, repoID int64) ([]repoShare, error) {
	me := viewer(ctx)
	rows, err := s.DB.QueryContext(ctx, `SELECT repos.id, `+repoLabelSQL+`, repos.slug, repos.org,
			(SELECT share FROM repo_sharing x WHERE x.repo_id = repos.id AND x.user_id = ?1),
			COALESCE(MAX(d.user_id = ?1), 0), COUNT(DISTINCT d.user_id),
			EXISTS (SELECT 1 FROM forge_repos f WHERE f.repo_id = repos.id),
			COALESCE((SELECT CASE WHEN q.decided_at IS NULL THEN 'pending' WHEN q.approved THEN 'approved' ELSE 'declined' END
				FROM repo_requests q WHERE q.repo_id = repos.id AND q.user_id = ?1), '')
		FROM repos
		LEFT JOIN checkouts c ON c.repo_id = repos.id AND c.status != 'deleted'
			AND c.device_id IN (SELECT id FROM devices WHERE revoked_at IS NULL)
		LEFT JOIN devices d ON d.id = c.device_id
		WHERE ?2 IN (0, repos.id) GROUP BY repos.id ORDER BY 2 COLLATE NOCASE`, me.ID, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []repoShare
	for rows.Next() {
		var x repoShare
		var choice sql.NullBool
		var onForge bool
		if err := rows.Scan(&x.ID, &x.Name, &x.Slug, &x.Org, &choice, &x.Mine, &x.People, &onForge, &x.Request); err != nil {
			return nil, err
		}
		if choice.Valid {
			x.Choice = "off"
			if choice.Bool {
				x.Choice = "on"
			}
		}
		show := x.Mine || me.Can(PermRepos) && (x.People > 0 || onForge)
		if !me.Can(PermRepos) {
			x.People = 0
		}
		if show {
			out = append(out, x)
		}
	}
	return out, rows.Err()
}

var errBadShare = errors.New("not a sharing choice")

// setShares applies the form's "mine_<id>" (default|on|off) and, from an
// admin, "org_<id>" (org|personal) to the listed projects. Fields for projects
// not listed are ignored: they aren't the viewer's to set.
func (s *Server) setShares(r *http.Request, shares []repoShare) error {
	ctx := r.Context()
	me := viewer(ctx)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var changed []string // for the audit log
	for _, x := range shares {
		id := strconv.FormatInt(x.ID, 10)
		if v := r.PostFormValue("mine_" + id); v != "" && x.Mine {
			switch v {
			case "default":
				_, err = tx.ExecContext(ctx, `DELETE FROM repo_sharing WHERE repo_id = ? AND user_id = ?`, x.ID, me.ID)
			case "on", "off":
				_, err = tx.ExecContext(ctx, `INSERT INTO repo_sharing (repo_id, user_id, share) VALUES (?, ?, ?)
					ON CONFLICT(repo_id, user_id) DO UPDATE SET share = excluded.share`, x.ID, me.ID, boolInt(v == "on"))
			default:
				err = errBadShare
			}
			if err != nil {
				return err
			}
		}
		if v := r.PostFormValue("org_" + id); v != "" && me.Can(PermRepos) {
			if v != "org" && v != "personal" {
				return errBadShare
			}
			if (v == "org") != x.Org {
				if err := setRepoOrg(ctx, tx, x.ID, v == "org"); err != nil {
					return err
				}
				changed = append(changed, x.Name+": "+v)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(changed) > 0 {
		s.audit(r, me.ID, "repo.level", "", strings.Join(changed, ", "))
	}
	s.Hub.NotifyUI()
	return nil
}

// sharingPage lists the sharing of all of the viewer's projects.
func (s *Server) sharingPage(w http.ResponseWriter, r *http.Request) {
	shares, err := s.repoShares(r.Context(), 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "sharing", "Sharing", shares)
}

func (s *Server) saveSharing(w http.ResponseWriter, r *http.Request) {
	shares, err := s.repoShares(r.Context(), 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.finishSharing(w, r, shares, "/sharing?flash=Saved")
}

// saveRepoSharing is the same for one project, from its page.
func (s *Server) saveRepoSharing(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	shares, err := s.repoShares(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(shares) == 0 {
		http.NotFound(w, r)
		return
	}
	s.finishSharing(w, r, shares, "/repos/"+url.PathEscape(shares[0].Slug)+"?flash=Saved#people")
}

func (s *Server) finishSharing(w http.ResponseWriter, r *http.Request, shares []repoShare, to string) {
	switch err := s.setShares(r, shares); {
	case errors.Is(err, errBadShare):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		s.fail(w, err)
	default:
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

// mergeSharing combines the sharing of two repos that turned out to be one,
// before the other's copies move. The result is the organization's if either
// was, but joining repos must not show anyone's work to more people than
// before: someone who has copies of a repo where they weren't shared keeps
// them so, by a choice of their own.
func mergeSharing(ctx context.Context, q execQuerier, target, other int64) error {
	// ea and eb: whether the user's copies are shared in each, NULL when they
	// have neither copies nor a choice there.
	if _, err := q.ExecContext(ctx, `INSERT INTO repo_sharing (repo_id, user_id, share)
		SELECT ?1, id, share FROM (
			SELECT id, chose, orgs, COALESCE(MIN(ea, eb), ea, eb) AS share FROM (
				SELECT u.id, a.share IS NOT NULL OR b.share IS NOT NULL AS chose, ra.org + rb.org AS orgs,
					CASE WHEN a.share IS NOT NULL THEN a.share WHEN EXISTS (SELECT 1 FROM checkouts c JOIN devices d ON d.id = c.device_id
						WHERE c.repo_id = ?1 AND c.status != 'deleted' AND d.user_id = u.id) THEN ra.org END AS ea,
					CASE WHEN b.share IS NOT NULL THEN b.share WHEN EXISTS (SELECT 1 FROM checkouts c JOIN devices d ON d.id = c.device_id
						WHERE c.repo_id = ?2 AND c.status != 'deleted' AND d.user_id = u.id) THEN rb.org END AS eb
				FROM users u JOIN repos ra ON ra.id = ?1 JOIN repos rb ON rb.id = ?2
				LEFT JOIN repo_sharing a ON a.repo_id = ?1 AND a.user_id = u.id
				LEFT JOIN repo_sharing b ON b.repo_id = ?2 AND b.user_id = u.id))
		WHERE chose OR orgs = 1 AND share = 0
		ON CONFLICT(repo_id, user_id) DO UPDATE SET share = excluded.share`, target, other); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE repos SET org = MAX(org,
		COALESCE((SELECT org FROM repos WHERE id = ?2), 0)) WHERE id = ?1`, target, other)
	return err
}
