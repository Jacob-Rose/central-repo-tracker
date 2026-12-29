package server

import (
	"context"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// The commit graph's history from forges: devices send only their newest
// commits, and a repo that's only on a forge has no device at all. Its
// default branch is read from the forge a page at a time, as far back as
// the graph has been scrolled, and cached (commits never change); a new tip
// reads only down to what's cached.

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
		s.readForgeHistory(ctx, from.id, from.account, from.full, from.tip, want)
	}

	cached, err := s.cachedHistory(ctx, from.id)
	if err != nil {
		return nil, tips, false
	}
	commits, missing := walkHistory(cached, from.tip)
	if len(commits) == 0 {
		// Nothing read for this tip yet (an offline server, a read-only
		// view, a forge that's down): the history as of the last one read.
		var last string
		_ = s.DB.QueryRowContext(ctx, `SELECT tip FROM forge_history WHERE forge_repo_id = ?`, from.id).Scan(&last)
		commits, _ = walkHistory(cached, last)
		return commits, tips, false
	}
	return commits, tips, missing != ""
}

// cachedHistory is every commit read so far from a forge repo, by SHA.
func (s *Server) cachedHistory(ctx context.Context, frID int64) (map[string]proto.GraphCommit, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT oid, parents, at, subject FROM forge_commits WHERE forge_repo_id = ?`, frID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]proto.GraphCommit{}
	for rows.Next() {
		var c proto.GraphCommit
		var parents string
		if err := rows.Scan(&c.OID, &parents, &c.At, &c.Subject); err != nil {
			return nil, err
		}
		c.Parents = strings.Fields(parents)
		out[c.OID] = c
	}
	return out, rows.Err()
}

// walkHistory returns the cached commits reachable from tip, and the SHA to
// read next: the newest one they lead to that isn't cached ("": none, the
// history is complete).
func walkHistory(cached map[string]proto.GraphCommit, tip string) (commits []proto.GraphCommit, missing string) {
	if tip == "" {
		return nil, ""
	}
	if _, ok := cached[tip]; !ok {
		return nil, tip
	}
	var missingAt int64 // the time of missing's child; its own isn't known
	seen := map[string]bool{tip: true}
	for stack := []string{tip}; len(stack) > 0; {
		c := cached[stack[len(stack)-1]]
		stack = stack[:len(stack)-1]
		commits = append(commits, c)
		for _, p := range c.Parents {
			if _, ok := cached[p]; !ok {
				if missing == "" || c.At > missingAt {
					missing, missingAt = p, c.At
				}
			} else if !seen[p] {
				seen[p] = true
				stack = append(stack, p)
			}
		}
	}
	return commits, missing
}

// readForgeHistory reads a forge repo's default branch from tip until want
// commits are cached, the branch's first commit is reached, or
// forgeHistoryPerView pages were read. Each read starts at a commit the
// cached ones lead to, so a new tip only costs what was pushed, and a forge
// that sends shorter pages than asked for (Gitea's default limit is 50)
// isn't mistaken for the end of the history.
func (s *Server) readForgeHistory(ctx context.Context, frID, account int64, full, tip string, want int) {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	cached, err := s.cachedHistory(ctx, frID)
	if err != nil {
		return
	}
	have, next := walkHistory(cached, tip)
	if next == "" || len(have) >= want {
		// A new tip that's already cached (a branch moved back) needs no reading.
		_, _ = s.DB.ExecContext(ctx, `UPDATE forge_history SET tip = ?, done = ? WHERE forge_repo_id = ? AND tip != ?`, tip, next == "", frID, tip)
		return
	}
	f, _, err := s.forgeClient(ctx, account)
	lister, ok := f.(forge.CommitLister)
	if err != nil || !ok {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, forgeHistoryTimeout)
	defer cancel()
	errMsg, pages := "", 0
	for pages < forgeHistoryPerView && len(have) < want && next != "" {
		cs, err := lister.Commits(rctx, full, next, 1, forgeHistoryPage)
		if err != nil {
			errMsg = err.Error()
			s.Log.Warn("forge history", "repo", full, "from", next, "err", err)
			break
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			break
		}
		for _, c := range cs {
			subj := c.Subject
			if len(subj) > proto.MaxGraphSubject {
				subj = strings.ToValidUTF8(subj[:proto.MaxGraphSubject], "") + "…"
			}
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO forge_commits (forge_repo_id, oid, parents, at, subject) VALUES (?, ?, ?, ?, ?)`,
				frID, c.OID, strings.Join(c.Parents, " "), c.At, subj)
			cached[c.OID] = proto.GraphCommit{OID: c.OID, Parents: c.Parents, At: c.At, Subject: subj}
		}
		if err := tx.Commit(); err != nil {
			break
		}
		pages++
		was := next
		if have, next = walkHistory(cached, tip); next == was {
			break // the forge didn't send the commit asked for
		}
	}
	if len(have) == 0 {
		return // keep the last tip that has a history
	}
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO forge_history (forge_repo_id, tip, pages, done, error, fetched_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(forge_repo_id) DO UPDATE SET tip = excluded.tip, pages = forge_history.pages + excluded.pages, done = excluded.done,
			error = excluded.error, fetched_at = excluded.fetched_at`, frID, tip, pages, next == "", errMsg, time.Now().Unix())
}
