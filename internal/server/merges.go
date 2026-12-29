package server

import (
	"context"
	"errors"

	"github.com/Jacob-Rose/central-repo-tracker/internal/forge"
)

// refreshMerges reads which commits a repo's merged pull requests landed as,
// adding to those known. pushedAt is the push it is read for.
func (s *Server) refreshMerges(ctx context.Context, f forge.Forge, frID int64, fullName string, pushedAt int64) error {
	var ms []forge.Merge
	if l, ok := f.(forge.MergeLister); ok {
		var since int64
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(merged_at), 0) FROM forge_merges WHERE forge_repo_id = ?`, frID).Scan(&since); err != nil {
			return err
		}
		var err error
		// Not allowed or turned off: branches just aren't drawn as merged.
		if ms, err = l.ListMerges(ctx, fullName, since); err != nil && !forge.Forbidden(err) && !errors.Is(err, forge.ErrNotFound) {
			return err
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range ms {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO forge_merges (forge_repo_id, number, head, head_oid, landed_oid, merged_at)
			VALUES (?, ?, ?, ?, ?, ?)`, frID, m.Number, m.Head, m.HeadOID, m.Landed, m.MergedAt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forge_repos SET merges_at = ? WHERE id = ?`, pushedAt, frID); err != nil {
		return err
	}
	return tx.Commit()
}

// repoMerges is the merged pull requests of a repo's forge copies.
func (s *Server) repoMerges(ctx context.Context, repoID int64) ([]forge.Merge, error) {
	own, args := scope(ctx, ownForge)
	rows, err := s.DB.QueryContext(ctx, `SELECT m.number, m.head, m.head_oid, m.landed_oid, m.merged_at FROM forge_merges m
		JOIN forge_repos fr ON fr.id = m.forge_repo_id JOIN forge_accounts a ON a.id = fr.account_id
		WHERE fr.repo_id = ?`+own+` ORDER BY m.merged_at, m.number`, append([]any{repoID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []forge.Merge
	for rows.Next() {
		var m forge.Merge
		if err := rows.Scan(&m.Number, &m.Head, &m.HeadOID, &m.Landed, &m.MergedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
