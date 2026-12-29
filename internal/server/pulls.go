package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
)

// Open pull requests of the tracked repos. They come from the forges, so
// they are the same on every computer; which of those has the branch checked
// out is added from the checkouts. Forge accounts decide who sees one: its
// own and the org-wide ones, like everything else read from a forge.

// --- sync ---

func hasPulls(ctx context.Context, tx *sql.Tx, frID int64) bool {
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM forge_repos r WHERE id = ? AND (pulls_error != ''
		OR EXISTS (SELECT 1 FROM forge_pulls p WHERE p.forge_repo_id = r.id))`, frID).Scan(&one) == nil
}

// refreshPulls replaces what is stored of a repo's open pull requests. The
// reviews of one take a call of their own, so only when it changed.
func (s *Server) refreshPulls(ctx context.Context, f forge.Forge, frID int64, fullName string) error {
	ps, err := f.ListPulls(ctx, fullName)
	problem := ""
	switch {
	case forge.Forbidden(err):
		problem = "the token may not read pull requests"
	case err != nil && !errors.Is(err, forge.ErrNotFound): // not found: turned off
		return err
	}
	type known struct {
		reviewers, review string
		at                int64
	}
	had := map[int]known{}
	rows, err := s.DB.QueryContext(ctx, `SELECT number, reviewers, review, reviewed_at FROM forge_pulls WHERE forge_repo_id = ?`, frID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n int
		var k known
		if err := rows.Scan(&n, &k.reviewers, &k.review, &k.at); err != nil {
			rows.Close()
			return err
		}
		had[n] = k
	}
	rows.Close()

	var firstErr error
	reviewed := make([]int64, len(ps))
	for i := range ps {
		p := &ps[i]
		if k, ok := had[p.Number]; ok && k.at != 0 && k.at == p.UpdatedAt {
			_ = json.Unmarshal([]byte(k.reviewers), &p.Reviewers)
			p.Review, reviewed[i] = k.review, k.at
			continue
		}
		if err := f.FillReview(ctx, fullName, p); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue // listed without its reviews, tried again next time
		}
		reviewed[i] = p.UpdatedAt
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM forge_pulls WHERE forge_repo_id = ?`, frID); err != nil {
		return err
	}
	for i, p := range ps {
		names, _ := json.Marshal(p.Reviewers)
		if _, err := tx.ExecContext(ctx, `INSERT INTO forge_pulls (forge_repo_id, number, title, url, author, head, base, fork, draft,
			reviewers, review, created_at, updated_at, reviewed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			frID, p.Number, p.Title, p.URL, p.Author, p.Head, p.Base, boolInt(p.Fork), boolInt(p.Draft),
			string(names), p.Review, p.CreatedAt, p.UpdatedAt, reviewed[i]); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forge_repos SET pulls_error = ? WHERE id = ?`, problem, frID); err != nil {
		return err
	}
	return errors.Join(tx.Commit(), firstErr)
}

// refreshPullsOf does so for forge repos a webhook named.
func (s *Server) refreshPullsOf(ctx context.Context, ids []int64) {
	if s.Offline {
		return
	}
	ctx = asSystem(ctx)
	s.forgeMu.Lock()
	defer s.forgeMu.Unlock()
	for _, id := range ids {
		var acc int64
		var name string
		var pushedAt int64
		err := s.DB.QueryRowContext(ctx, `SELECT account_id, full_name, pushed_at FROM forge_repos WHERE id = ? AND archived = 0`, id).Scan(&acc, &name, &pushedAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err == nil {
			var f forge.Forge
			if f, _, err = s.forgeClient(ctx, acc); err == nil {
				err = errors.Join(s.refreshPulls(ctx, f, id, name), s.refreshMerges(ctx, f, id, name, pushedAt))
			}
		}
		if err != nil {
			s.Log.Warn("pull requests", "repo", name, "err", err)
		}
	}
	s.Hub.NotifyUI()
}

// --- page ---

type pullRow struct {
	forge.Pull
	RepoID             int64
	RepoName, RepoSlug string // RepoSlug "" when the tracker has no page for it
	Host               string
	ForMe              bool // the viewer is asked to review it
	ByMe               bool
	mine               bool // in a repo of the viewer's own
	Copies             []*Checkout
}

// Waiting is who was asked to review, for people.
func (p *pullRow) Waiting() []string {
	out := make([]string, len(p.Reviewers))
	for i, r := range p.Reviewers {
		out[i] = r
		if t, ok := strings.CutPrefix(r, "team:"); ok {
			out[i] = t + " (team)"
		}
	}
	return out
}

func (p *pullRow) State() Badge {
	switch {
	case p.Draft:
		return Badge{Text: "draft", Class: "muted"}
	case p.Review == forge.ReviewChanges:
		return Badge{Text: "changes requested", Class: "alert"}
	case p.Review == forge.ReviewApproved && len(p.Reviewers) == 0:
		return Badge{Text: "approved", Class: "clean"}
	case p.Review == forge.ReviewApproved:
		return Badge{Text: "approved, more asked", Class: "info"}
	case len(p.Reviewers) > 0:
		return Badge{Text: "waiting for review", Class: "warn"}
	}
	return Badge{Text: "open", Class: "info"}
}

// loadPulls lists the open pull requests the viewer sees, the last updated
// first. In the personal view those are of their own repos and the ones they
// wrote or are asked to review; in the organization view, all they may see.
func (s *Server) loadPulls(ctx context.Context) ([]*pullRow, error) {
	var uid int64
	personal := false
	if u := viewer(ctx); u != nil {
		uid, personal = u.ID, u.Personal
	}
	// Who the viewer is on each forge.
	me := map[string]bool{}
	arows, err := s.DB.QueryContext(ctx, `SELECT host, username FROM forge_accounts WHERE user_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	for arows.Next() {
		var h, n string
		if err := arows.Scan(&h, &n); err != nil {
			arows.Close()
			return nil, err
		}
		me[h+"\x00"+strings.ToLower(n)] = true
	}
	arows.Close()

	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT p.number, p.title, p.url, p.author, p.head, p.base, p.fork, p.draft, p.reviewers, p.review,
			p.created_at, p.updated_at, COALESCE(fr.repo_id, 0), fr.full_name, a.host,
			a.user_id IS ? OR EXISTS (SELECT 1 FROM checkouts c JOIN devices d ON d.id = c.device_id
				WHERE c.repo_id = fr.repo_id AND c.status != 'deleted' AND d.revoked_at IS NULL AND d.user_id = ?)
		FROM forge_pulls p JOIN forge_repos fr ON fr.id = p.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		LEFT JOIN repos r ON r.id = fr.repo_id
		WHERE fr.archived = 0 AND COALESCE(r.archived_at, 0) = 0`+own, append([]any{uid, uid}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byURL := map[string]*pullRow{}
	var all []*pullRow
	for rows.Next() {
		p := &pullRow{}
		var names string
		if err := rows.Scan(&p.Number, &p.Title, &p.URL, &p.Author, &p.Head, &p.Base, &p.Fork, &p.Draft, &names, &p.Review,
			&p.CreatedAt, &p.UpdatedAt, &p.RepoID, &p.RepoName, &p.Host, &p.mine); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(names), &p.Reviewers)
		is := func(name string) bool { return me[p.Host+"\x00"+strings.ToLower(name)] }
		p.ByMe = is(p.Author)
		p.ForMe = !p.ByMe && slices.ContainsFunc(p.Reviewers, is)
		// Two people's accounts can list the same one; keep the newer.
		if o := byURL[p.URL]; o != nil {
			p.mine = p.mine || o.mine
			o.mine = p.mine
			if p.UpdatedAt > o.UpdatedAt {
				*o = *p
			}
			continue
		}
		byURL[p.URL] = p
		all = append(all, p)
	}
	if personal {
		all = slices.DeleteFunc(all, func(p *pullRow) bool { return !p.mine && !p.ByMe && !p.ForMe })
	}
	slices.SortFunc(all, func(a, b *pullRow) int {
		return cmp.Or(cmp.Compare(b.UpdatedAt, a.UpdatedAt), cmp.Compare(a.URL, b.URL))
	})
	return all, rows.Err()
}

// waitingReviews counts what the viewer is asked to review, for the menu.
func (s *Server) waitingReviews(ctx context.Context) int {
	ps, err := s.loadPulls(ctx)
	if err != nil {
		s.Log.Warn("pull requests", "err", err)
	}
	n := 0
	for _, p := range ps {
		if p.ForMe {
			n++
		}
	}
	return n
}

type pullsData struct {
	ForMe, ByMe, Others []*pullRow
	Accounts            int      // forge accounts that can have pull requests
	Blocked             []string // hosts with a token that can't read them
}

func (s *Server) pullsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ps, err := s.loadPulls(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	names, err := s.repoLabels(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	cos, err := s.loadCheckouts(ctx, 0, false)
	if err == nil {
		cos, err = s.withShared(ctx, 0, cos)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	type branch struct {
		repo int64
		name string
	}
	on := map[branch][]*Checkout{}
	for _, c := range cos {
		on[branch{c.RepoID, c.Branch}] = append(on[branch{c.RepoID, c.Branch}], c)
	}

	var d pullsData
	for _, p := range ps {
		if l, ok := names[p.RepoID]; ok {
			p.RepoName, p.RepoSlug = l.Name, l.Slug
		}
		if !p.Fork && p.RepoID != 0 { // a fork's "main" isn't this repo's
			p.Copies = on[branch{p.RepoID, p.Head}]
		}
		switch {
		case p.ForMe:
			d.ForMe = append(d.ForMe, p)
		case p.ByMe:
			d.ByMe = append(d.ByMe, p)
		default:
			d.Others = append(d.Others, p)
		}
	}
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT a.host, a.kind != 'git',
			EXISTS (SELECT 1 FROM forge_repos fr WHERE fr.account_id = a.id AND fr.pulls_error != '')
		FROM forge_accounts a WHERE 1=1`+own+` ORDER BY a.host`, args...)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var host string
		var can, blocked bool
		if err := rows.Scan(&host, &can, &blocked); err != nil {
			s.fail(w, err)
			return
		}
		d.Accounts += boolInt(can)
		if blocked && !slices.Contains(d.Blocked, host) {
			d.Blocked = append(d.Blocked, host)
		}
	}
	s.render(w, r, "pulls", "Pull requests", d)
}
