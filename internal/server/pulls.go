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
	s.refreshHooked(ctx, "pull requests", ids, func(ctx context.Context, f forge.Forge, id int64, name string, pushedAt int64) error {
		return errors.Join(s.refreshPulls(ctx, f, id, name), s.refreshMerges(ctx, f, id, name, pushedAt))
	})
}

// refreshHooked reads something again of forge repos a webhook named.
func (s *Server) refreshHooked(ctx context.Context, what string, ids []int64,
	refresh func(ctx context.Context, f forge.Forge, id int64, name string, pushedAt int64) error) {
	if s.Offline {
		return
	}
	ctx = asSystem(ctx)
	s.forgeMu.Lock()
	defer s.forgeMu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return // the server is stopping
		}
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
				err = refresh(ctx, f, id, name, pushedAt)
			}
		}
		if err != nil && ctx.Err() == nil {
			s.Log.Warn(what, "repo", name, "err", err)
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

func loginKey(host, name string) string { return host + "\x00" + strings.ToLower(name) }

// forgeLogins is who the viewer is: their id (0: nobody), whether they look
// at their own work only, and their usernames on the forges, by loginKey.
func (s *Server) forgeLogins(ctx context.Context) (uid int64, personal bool, me map[string]bool, err error) {
	if u := viewer(ctx); u != nil {
		uid, personal = u.ID, u.Personal
	}
	me = map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT host, username FROM forge_accounts WHERE user_id = ?`, uid)
	if err != nil {
		return uid, personal, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h, n string
		if err := rows.Scan(&h, &n); err != nil {
			return uid, personal, nil, err
		}
		me[loginKey(h, n)] = true
	}
	return uid, personal, me, rows.Err()
}

// ownRepoSQL is whether a forge repo (fr, of account a) is the viewer's own:
// their account lists it or they have a copy. Takes their id twice.
const ownRepoSQL = `a.user_id IS ? OR EXISTS (SELECT 1 FROM checkouts c JOIN devices d ON d.id = c.device_id
				WHERE c.repo_id = fr.repo_id AND c.status != 'deleted' AND d.revoked_at IS NULL AND d.user_id = ?)`

// loadPulls lists the open pull requests the viewer sees, the last updated
// first. In the personal view those are of their own repos and the ones they
// wrote or are asked to review; in the organization view, all they may see.
func (s *Server) loadPulls(ctx context.Context) ([]*pullRow, error) {
	uid, personal, me, err := s.forgeLogins(ctx)
	if err != nil {
		return nil, err
	}
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT p.number, p.title, p.url, p.author, p.head, p.base, p.fork, p.draft, p.reviewers, p.review,
			p.created_at, p.updated_at, COALESCE(fr.repo_id, 0), fr.full_name, a.host,
			`+ownRepoSQL+`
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
		is := func(name string) bool { return me[loginKey(p.Host, name)] }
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
	if d.Accounts, d.Blocked, err = s.forgesReading(ctx, "pulls_error"); err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "pulls", "Pull requests", d)
}

// forgesReading counts the viewer's forge accounts that have more than git,
// and lists the hosts where errCol (of forge_repos) says a token can't read.
func (s *Server) forgesReading(ctx context.Context, errCol string) (accounts int, blocked []string, err error) {
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT a.host, a.kind != 'git',
			EXISTS (SELECT 1 FROM forge_repos fr WHERE fr.account_id = a.id AND fr.`+errCol+` != '')
		FROM forge_accounts a WHERE 1=1`+own+` ORDER BY a.host`, args...)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var host string
		var can, no bool
		if err := rows.Scan(&host, &can, &no); err != nil {
			return 0, nil, err
		}
		accounts += boolInt(can)
		if no && !slices.Contains(blocked, host) {
			blocked = append(blocked, host)
		}
	}
	return accounts, blocked, rows.Err()
}
