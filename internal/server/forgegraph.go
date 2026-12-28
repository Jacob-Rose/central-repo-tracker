package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The commit graph's history from forges: devices send only their newest
// commits, and a repo that's only on a forge has no device at all. Its
// default branch is read from the forge a page at a time, as far back as
// the graph has been scrolled, and cached (commits never change); a new tip
// starts it over.

const (
	forgeHistoryPage    = 100
	forgeHistoryPerView = 3 // pages read at most per graph render
	forgeHistoryTimeout = 8 * time.Second
)

// forgeTip is a forge branch's tip, for labeling the graph.
type forgeTip struct {
	Host, Branch, OID string
}

// forgeHistory returns the cached history of the repo's forge copy that can
// list commits, reading more pages first (unless fetch is false) until there
// are at least want commits. more reports whether older history remains.
func (s *Server) forgeHistory(ctx context.Context, repoID int64, want int, fetch bool) (commits []proto.GraphCommit, tips []forgeTip, more bool) {
	own, args := scope(ctx, ownForge)
	args = append([]any{repoID}, args...)
	rows, err := s.DB.QueryContext(ctx, `SELECT fr.id, fr.account_id, a.kind, a.host, fr.full_name, fr.default_branch,
			COALESCE((SELECT oid FROM forge_branches b WHERE b.forge_repo_id = fr.id AND b.name = fr.default_branch), '')
		FROM forge_repos fr JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.repo_id = ?`+own+` ORDER BY fr.mirror, fr.pushed_at DESC, fr.id`, args...)
	if err != nil {
		return nil, nil, false
	}
	type src struct {
		id, account          int64
		kind, host, full, br string
		tip                  string
	}
	var srcs []src
	for rows.Next() {
		var x src
		if rows.Scan(&x.id, &x.account, &x.kind, &x.host, &x.full, &x.br, &x.tip) == nil {
			srcs = append(srcs, x)
		}
	}
	rows.Close()
	if len(srcs) == 0 {
		return nil, nil, false
	}
	// Every forge copy's branch tips label the graph.
	brows, err := s.DB.QueryContext(ctx, `SELECT a.host, b.name, b.oid FROM forge_branches b
		JOIN forge_repos fr ON fr.id = b.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.repo_id = ?`+own+` ORDER BY a.host, b.name`, args...)
	if err == nil {
		for brows.Next() {
			var t forgeTip
			if brows.Scan(&t.Host, &t.Branch, &t.OID) == nil {
				tips = append(tips, t)
			}
		}
		brows.Close()
	}

	// History comes from one copy: the first (not a mirror, pushed most
	// recently) whose forge lists commits.
	var from *src
	for i := range srcs {
		if srcs[i].tip != "" && (srcs[i].kind == "github" || srcs[i].kind == "gitea" || srcs[i].kind == "gitlab") {
			from = &srcs[i]
			break
		}
	}
	if from == nil {
		return nil, tips, false
	}
	if fetch && !s.Offline {
		s.readForgeHistory(ctx, from.id, from.account, from.full, from.br, from.tip, want)
	}

	var done int
	var tip string
	if s.DB.QueryRowContext(ctx, `SELECT tip, done FROM forge_history WHERE forge_repo_id = ?`, from.id).Scan(&tip, &done) != nil || tip != from.tip {
		return nil, tips, false // nothing read for this tip: unavailable
	}
	crows, err := s.DB.QueryContext(ctx, `SELECT oid, parents, at, subject FROM forge_commits WHERE forge_repo_id = ?`, from.id)
	if err != nil {
		return nil, tips, false
	}
	defer crows.Close()
	for crows.Next() {
		var c proto.GraphCommit
		var parents string
		if crows.Scan(&c.OID, &parents, &c.At, &c.Subject) == nil {
			c.Parents = strings.Fields(parents)
			commits = append(commits, c)
		}
	}
	return commits, tips, done == 0
}

// readForgeHistory reads pages of a forge repo's default branch from tip
// until want commits are cached, the branch's first commit is reached, or
// forgeHistoryPerView pages were read.
func (s *Server) readForgeHistory(ctx context.Context, frID, account int64, full, branch, tip string, want int) {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	var oldTip, errMsg string
	var pages, done int
	err := s.DB.QueryRowContext(ctx, `SELECT tip, pages, done, error FROM forge_history WHERE forge_repo_id = ?`, frID).
		Scan(&oldTip, &pages, &done, &errMsg)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if oldTip != tip { // pushed (or first time): start over from the new tip
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM forge_commits WHERE forge_repo_id = ?`, frID); err != nil {
			return
		}
		pages, done = 0, 0
	}
	var have int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM forge_commits WHERE forge_repo_id = ?`, frID).Scan(&have)
	if done == 1 || have >= want && oldTip == tip {
		return
	}
	f, _, err := s.forgeClient(ctx, account)
	lister, ok := f.(forge.CommitLister)
	if err != nil || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, forgeHistoryTimeout)
	defer cancel()
	errMsg = ""
	for read := 0; read < forgeHistoryPerView && have < want && done == 0; read++ {
		cs, err := lister.Commits(ctx, full, tip, pages+1, forgeHistoryPage)
		if err != nil {
			errMsg = err.Error()
			s.Log.Warn("forge history", "repo", full, "page", pages+1, "err", err)
			break
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			break
		}
		for _, c := range cs {
			subj := c.Subject
			if len(subj) > proto.MaxGraphSubject {
				subj = subj[:proto.MaxGraphSubject]
			}
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO forge_commits (forge_repo_id, oid, parents, at, subject) VALUES (?, ?, ?, ?, ?)`,
				frID, c.OID, strings.Join(c.Parents, " "), c.At, subj)
		}
		if err := tx.Commit(); err != nil {
			break
		}
		pages++
		have += len(cs)
		if len(cs) < forgeHistoryPage {
			done = 1
		}
	}
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO forge_history (forge_repo_id, tip, pages, done, error, fetched_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(forge_repo_id) DO UPDATE SET tip = excluded.tip, pages = excluded.pages, done = excluded.done,
			error = excluded.error, fetched_at = excluded.fetched_at`, frID, tip, pages, done, errMsg, time.Now().Unix())
}
