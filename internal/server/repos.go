package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// applySnapshot upserts one checkout. Returns whether anything changed.
func applySnapshot(ctx context.Context, tx *sql.Tx, dev string, seq, skew int64, hash string, snap *proto.Snapshot) (bool, error) {
	var (
		id       int64
		lastSeq  int64
		oldHash  string
		oldState string
		oldStat  string
	)
	err := tx.QueryRowContext(ctx, `SELECT id, last_seq, state_hash, state, status FROM checkouts WHERE device_id = ? AND key = ?`,
		dev, snap.CheckoutKey).Scan(&id, &lastSeq, &oldHash, &oldState, &oldStat)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if exists && lastSeq >= seq {
		return false, nil // stale or duplicate
	}
	if hash == "" {
		hash, _ = snap.StateHash()
	}

	repoID, err := resolveRepo(ctx, tx, dev, snap)
	if err != nil {
		return false, err
	}

	adj := func(t int64) int64 {
		if t == 0 {
			return 0
		}
		return t + skew
	}
	ahead := 0
	if snap.Upstream != nil {
		ahead = snap.Upstream.Ahead
	}
	tool := ""
	if snap.Agent != nil {
		tool = snap.Agent.Tool
	}
	state, _ := json.Marshal(snap)
	now := time.Now().Unix()

	_, err = tx.ExecContext(ctx, `INSERT INTO checkouts (device_id, key, repo_id, kind, parent_key, name, display_path,
			branch, head_oid, state, state_hash, last_seq, observed_at, dirty_since, last_activity, is_dirty, ahead,
			agent_tool, status, updated_at, shared_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'live', ?, ?)
		ON CONFLICT(device_id, key) DO UPDATE SET repo_id = excluded.repo_id, kind = excluded.kind,
			parent_key = excluded.parent_key, name = excluded.name, display_path = excluded.display_path,
			branch = excluded.branch, head_oid = excluded.head_oid, state = excluded.state,
			state_hash = excluded.state_hash, last_seq = excluded.last_seq, observed_at = excluded.observed_at,
			dirty_since = excluded.dirty_since, last_activity = excluded.last_activity, is_dirty = excluded.is_dirty,
			ahead = excluded.ahead, agent_tool = excluded.agent_tool, status = 'live', updated_at = excluded.updated_at,
			shared_key = excluded.shared_key, gone = 0`,
		dev, snap.CheckoutKey, repoID, string(snap.Kind), snap.ParentKey, snap.Name, snap.DisplayPath,
		snap.Head.Branch, snap.Head.OID, string(state), hash, seq, adj(snap.ObservedAt), adj(snap.DirtySince),
		adj(snap.LastActivity), boolInt(snap.Counts.Dirty()), ahead, tool, now, snap.SharedKey)
	if err != nil {
		return false, err
	}
	if err := saveHistory(ctx, tx, dev, snap); err != nil {
		return false, err
	}

	if !exists {
		return true, addEvent(ctx, tx, dev, snap.CheckoutKey, "first reported")
	}
	if oldHash == hash && oldStat == "live" {
		return false, nil
	}
	var old proto.Snapshot
	_ = json.Unmarshal([]byte(oldState), &old)
	summary := diffSummary(&old, snap)
	if oldStat != "live" {
		summary = strings.TrimPrefix(summary+"; status "+oldStat+" → live", "; ")
	}
	if summary != "" {
		if err := addEvent(ctx, tx, dev, snap.CheckoutKey, summary); err != nil {
			return false, err
		}
	}
	return true, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func addEvent(ctx context.Context, tx *sql.Tx, dev, key, summary string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO checkout_events (checkout_id, at, summary)
		SELECT id, ?, ? FROM checkouts WHERE device_id = ? AND key = ?`, time.Now().Unix(), summary, dev, key)
	return err
}

// diffSummary describes what changed between two snapshots, for the history.
func diffSummary(a, b *proto.Snapshot) string {
	var parts []string
	add := func(format string, args ...any) { parts = append(parts, fmt.Sprintf(format, args...)) }
	if a.Head.Branch != b.Head.Branch {
		add("branch %s → %s", orDash(a.Head.Branch), orDash(b.Head.Branch))
	} else if a.Head.OID != b.Head.OID && b.Head.OID != "" {
		add("HEAD → %s", shortOID(b.Head.OID))
	}
	cnt := func(name string, x, y int) {
		if x != y {
			add("%s %d → %d", name, x, y)
		}
	}
	cnt("staged", a.Counts.Staged, b.Counts.Staged)
	cnt("modified", a.Counts.Unstaged, b.Counts.Unstaged)
	cnt("untracked", a.Counts.Untracked, b.Counts.Untracked)
	cnt("conflicted", a.Counts.Conflicted, b.Counts.Conflicted)
	ua, ub := upAhead(a), upAhead(b)
	cnt("unpushed", ua, ub)
	if a.Op != b.Op {
		if b.Op == "" {
			add("%s finished", a.Op)
		} else {
			add("%s started", b.Op)
		}
	}
	sa, sb := 0, 0
	if a.Stash != nil {
		sa = a.Stash.Count
	}
	if b.Stash != nil {
		sb = b.Stash.Count
	}
	cnt("stash", sa, sb)
	if b.Worktree != nil && b.Worktree.Missing && (a.Worktree == nil || !a.Worktree.Missing) {
		add("worktree directory disappeared")
	}
	return strings.Join(parts, "; ")
}

// neverPushed reports whether the current branch has commits and no upstream.
// One with nothing beyond the default branch (base) has nothing to push.
func neverPushed(s *proto.Snapshot, base *proto.BranchBase) bool {
	return s.Upstream == nil && s.Head.Branch != "" && !s.Head.Detached && !s.Head.Unborn &&
		len(s.RepoHints.Remotes) > 0 && (base == nil || base.Ahead > 0)
}

func upAhead(s *proto.Snapshot) int {
	if s.Upstream == nil {
		return 0
	}
	return s.Upstream.Ahead
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func shortOID(o string) string {
	if len(o) > 8 {
		return o[:8]
	}
	return o
}

// resolveRepo maps a snapshot onto a canonical repo. Remote URLs are strong
// identities: any shared remote means the same repo, and a checkout whose
// remotes point at two known repos (e.g. GitHub + Gitea mirrors) merges them.
// Root commits are weak: used only for repos with no remotes, because forks
// and template-based repos share root commits.
func resolveRepo(ctx context.Context, tx *sql.Tx, dev string, snap *proto.Snapshot) (int64, error) {
	// A linked worktree always belongs to its parent's repo, whether or not
	// its own state could be read (e.g. its directory is gone).
	if snap.ParentKey != "" {
		var pid sql.NullInt64
		_ = tx.QueryRowContext(ctx, `SELECT repo_id FROM checkouts WHERE device_id = ? AND key = ?`, dev, snap.ParentKey).Scan(&pid)
		if pid.Valid {
			return pid.Int64, nil
		}
	}
	var urls []string
	for _, r := range snap.RepoHints.Remotes {
		urls = append(urls, r.URL)
	}
	if len(urls) > 0 {
		// Also the key of the repository each URL points at (another host
		// name for a connected forge, a differently cased path).
		ix, err := loadRemoteIndex(ctx, tx)
		if err != nil {
			return 0, err
		}
		for _, u := range urls {
			if k, _ := ix.Resolve(u); k != u && k != "" {
				urls = append(urls, k)
			}
		}
	}
	slices.Sort(urls)
	urls = slices.Compact(urls)

	if len(urls) > 0 {
		ids, err := identityCands(ctx, tx, "remote_url", urls, "remote_url")
		if err != nil {
			return 0, err
		}
		// Same history (root commit) and same name: the same project on
		// another host, e.g. GitHub here and a Gitea copy on another device.
		name := repoName(urls[0], snap.Name)
		kin, err := rootKin(ctx, tx, snap.RepoHints.RootCommits, name)
		if err != nil {
			return 0, err
		}
		kin = append(kin, historyKin(ctx, tx, dev, snap)...)
		var target int64
		switch {
		case len(ids) > 0:
			target = ids[0].id
		case len(kin) > 0:
			target = kin[0].id
		default:
			if target, err = createRepo(ctx, tx, name); err != nil {
				return 0, err
			}
		}
		if _, err := safeMerge(ctx, tx, target, append(ids, kin...)); err != nil {
			return 0, err
		}
		for _, u := range urls {
			// A URL the user split off stays with its own repo.
			var owner int64
			if tx.QueryRowContext(ctx, `SELECT repo_id FROM repo_identities WHERE kind = 'remote_url' AND value = ?`, u).Scan(&owner) == nil &&
				owner != target {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO repo_identities (kind, value, repo_id) VALUES ('remote_url', ?, ?)
				ON CONFLICT(kind, value) DO UPDATE SET repo_id = excluded.repo_id`, u, target); err != nil {
				return 0, err
			}
		}
		for _, rc := range snap.RepoHints.RootCommits {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repo_identities (kind, value, repo_id) VALUES ('root_commit', ?, ?)`, rc, target); err != nil {
				return 0, err
			}
		}
		return target, nil
	}

	// No remotes: match by root commit and name (unrelated repos can share a
	// root commit, e.g. ones made from the same template), else by this
	// checkout's previous repo.
	// Shared recent history joins it with any other copy of the project.
	ids, err := rootKin(ctx, tx, snap.RepoHints.RootCommits, snap.Name)
	if err != nil {
		return 0, err
	}
	if len(ids) > 0 {
		if _, err := safeMerge(ctx, tx, ids[0].id, historyKin(ctx, tx, dev, snap)); err != nil {
			return 0, err
		}
		return ids[0].id, nil
	}
	var prev sql.NullInt64
	_ = tx.QueryRowContext(ctx, `SELECT repo_id FROM checkouts WHERE device_id = ? AND key = ?`, dev, snap.CheckoutKey).Scan(&prev)
	target := prev.Int64
	kin := historyKin(ctx, tx, dev, snap)
	switch {
	case prev.Valid:
	case len(kin) > 0:
		target = kin[0].id
	default:
		if target, err = createRepo(ctx, tx, snap.Name); err != nil {
			return 0, err
		}
	}
	if _, err := safeMerge(ctx, tx, target, kin); err != nil {
		return 0, err
	}
	for _, rc := range snap.RepoHints.RootCommits {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repo_identities (kind, value, repo_id) VALUES ('root_commit', ?, ?)`, rc, target); err != nil {
			return 0, err
		}
	}
	return target, nil
}

// mergeCand is a repo that turned out to be the same project as another,
// with why: reason is one of remote_url, root_commit+name, history,
// forge_mirror or forge_commits (two forges share a commit), detail the URL, root commit or checkout that matched. Merges
// are recorded in repo_merges with both.
type mergeCand struct {
	id             int64
	reason, detail string
}

// identityCands returns the repos owning any of values, by id, each with the
// first value that matched it.
func identityCands(ctx context.Context, tx *sql.Tx, kind string, values []string, reason string) ([]mergeCand, error) {
	seen := map[int64]bool{}
	var out []mergeCand
	for _, v := range values {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT repo_id FROM repo_identities WHERE kind = ? AND value = ?`, kind, v).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, mergeCand{id: id, reason: reason, detail: v})
		}
	}
	slices.SortFunc(out, func(a, b mergeCand) int { return cmp.Compare(a.id, b.id) })
	return out, nil
}

func createRepo(ctx context.Context, tx *sql.Tx, name string) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO repos (name, created_at) VALUES (?, ?)`, name, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, err = setSlug(ctx, tx, id)
	return id, err
}

// repoTables lists every table with a repo_id column that a merge must repoint.
var repoTables = []string{"ci_status", "repo_identities", "checkouts", "forge_repos", "attention_items", "repo_slugs", "repo_requests"}

func mergeRepos(ctx context.Context, tx *sql.Tx, target int64, others []mergeCand) error {
	for _, m := range others {
		o := m.id
		var name, title, slug string
		_ = tx.QueryRowContext(ctx, `SELECT name, title, slug FROM repos WHERE id = ?`, o).Scan(&name, &title, &slug)
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_merges (at, target, merged, name, reason, detail) VALUES (?, ?, ?, ?, ?, ?)`,
			time.Now().Unix(), target, o, name, m.reason, m.detail); err != nil {
			return err
		}
		if err := mergeSharing(ctx, tx, target, o); err != nil {
			return err
		}
		for _, t := range repoTables {
			if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE `+t+` SET repo_id = ? WHERE repo_id = ?`, target, o); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, o); err != nil {
			return err
		}
		// Its URL leads to the project it joined, and a name the user gave
		// it carries over unless that project has one of its own.
		if slug != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO repo_slugs (slug, repo_id) VALUES (?, ?)`, slug, target); err != nil {
				return err
			}
		}
		if title != "" {
			res, err := tx.ExecContext(ctx, `UPDATE repos SET title = ? WHERE id = ? AND title = ''`, title, target)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if _, err := setSlug(ctx, tx, target); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rootKin finds repos sharing a root commit and a name (case-insensitive).
func rootKin(ctx context.Context, tx *sql.Tx, roots []string, name string) ([]mergeCand, error) {
	ids, err := identityCands(ctx, tx, "root_commit", roots, "root_commit+name")
	if err != nil {
		return nil, err
	}
	var out []mergeCand
	for _, c := range ids {
		var n string
		if tx.QueryRowContext(ctx, `SELECT name FROM repos WHERE id = ?`, c.id).Scan(&n) == nil && strings.EqualFold(n, name) {
			out = append(out, c)
		}
	}
	return out, nil
}

// historyKin finds repos with another checkout holding the same project's
// history: one copy's newest commits are in the other's history, however far
// behind it is (see proto.History). Checkouts sharing a history sample or a
// root commit are candidates; their full summaries decide, which keeps
// projects that only started from the same template apart.
func historyKin(ctx context.Context, tx *sql.Tx, dev string, snap *proto.Snapshot) []mergeCand {
	hist := snap.RepoHints.History
	if hist == nil {
		return nil
	}
	seen := map[int64]bool{} // checkout ids
	var out []mergeCand
	check := func(join, where string, vals []string, extra ...any) {
		if len(vals) == 0 {
			return
		}
		args := append([]any{dev, snap.CheckoutKey}, extra...)
		for _, v := range vals {
			args = append(args, v)
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.id, c.repo_id, c.state FROM checkouts c `+join+`
			WHERE c.repo_id IS NOT NULL AND NOT (c.device_id = ? AND c.key = ?) AND `+where+
			` IN (?`+strings.Repeat(",?", len(vals)-1)+`)`, args...)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var cid, rid int64
			var state string
			if rows.Scan(&cid, &rid, &state) != nil || seen[cid] {
				continue
			}
			seen[cid] = true
			var other proto.Snapshot
			if json.Unmarshal([]byte(state), &other) == nil && hist.SameProject(other.RepoHints.History) &&
				!slices.ContainsFunc(out, func(m mergeCand) bool { return m.id == rid }) {
				out = append(out, mergeCand{id: rid, reason: "history", detail: "checkout " + itoa(cid) + " " + other.DisplayPath})
			}
		}
	}
	for lv, fps := range hist.Samples {
		check(`JOIN checkout_history h ON h.checkout_id = c.id`, `h.level = ? AND h.fp`, fps, lv)
	}
	check(`JOIN repo_identities i ON i.repo_id = c.repo_id AND i.kind = 'root_commit'`, `i.value`, snap.RepoHints.RootCommits)
	slices.SortFunc(out, func(a, b mergeCand) int { return cmp.Compare(a.id, b.id) })
	return out
}

// saveHistory replaces the history samples indexed for this checkout.
func saveHistory(ctx context.Context, tx *sql.Tx, dev string, snap *proto.Snapshot) error {
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM checkouts WHERE device_id = ? AND key = ?`, dev, snap.CheckoutKey).Scan(&id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM checkout_history WHERE checkout_id = ?`, id); err != nil {
		return err
	}
	if snap.RepoHints.History == nil {
		return nil
	}
	for lv, fps := range snap.RepoHints.History.Samples {
		for _, fp := range fps {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO checkout_history (checkout_id, level, fp) VALUES (?, ?, ?)`,
				id, lv, fp); err != nil {
				return err
			}
		}
	}
	return nil
}

// separated reports whether the user split these two repos apart. Splitting
// by hand is gone (history matching made it unnecessary), but splits made
// with earlier versions still hold.
func separated(ctx context.Context, tx *sql.Tx, a, b int64) bool {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM repo_separations s
		JOIN repo_identities ia ON ia.kind = 'remote_url' AND ia.value = s.a AND ia.repo_id = ?
		JOIN repo_identities ib ON ib.kind = 'remote_url' AND ib.value = s.b AND ib.repo_id = ? LIMIT 1`, a, b).Scan(&one)
	return err == nil
}

// safeMerge merges others into target, except repos the user separated from
// it. Returns the ids actually merged.
func safeMerge(ctx context.Context, tx *sql.Tx, target int64, others []mergeCand) ([]mergeCand, error) {
	var ok []mergeCand
	seen := map[int64]bool{target: true}
	for _, o := range others {
		if seen[o.id] {
			continue
		}
		seen[o.id] = true
		if !separated(ctx, tx, target, o.id) {
			ok = append(ok, o)
		}
	}
	return ok, mergeRepos(ctx, tx, target, ok)
}

// repoName is the last path segment of a normalized remote URL.
func repoName(url, fallback string) string {
	if url == "" {
		return fallback
	}
	return path.Base(url)
}
