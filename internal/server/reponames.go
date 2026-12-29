package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Project names and URLs. A repo's automatic name (repos.name) is its first
// copy's and is what identity matching compares; the user may give the
// project another name (repos.title), which is what's shown. Each project
// has a URL slug made from the shown name; slugs it had before (renames,
// repos merged into it) stay in repo_slugs so old links keep working.

// repoLabelSQL is the shown name of a project, for SELECTs from repos.
const repoLabelSQL = `COALESCE(NULLIF(repos.title, ''), repos.name)`

type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// slugify turns a name into a URL path segment: lower case letters, digits,
// '.', '_' and '-', with any other run of characters as one '-'.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '.' || r == '_':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	s := strings.Trim(b.String(), ".")
	if s == "" {
		return "repo"
	}
	return s
}

// freeSlug returns base, or base-2, base-3, … : the first that no project
// other than self uses as its URL. A project's earlier slug may be taken
// over; the alias is dropped when it is.
func freeSlug(ctx context.Context, q execQuerier, base string, self int64) (string, error) {
	for i := 1; ; i++ {
		s := base
		if i > 1 {
			s = base + "-" + strconv.Itoa(i)
		}
		var id int64
		err := q.QueryRowContext(ctx, `SELECT id FROM repos WHERE slug = ?`, s).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && id == self {
			return s, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// setSlug gives repo id the slug for its shown name, keeping the slug it had
// as an alias. Returns the slug.
func setSlug(ctx context.Context, q execQuerier, id int64) (string, error) {
	var label, old string
	if err := q.QueryRowContext(ctx, `SELECT `+repoLabelSQL+`, slug FROM repos WHERE id = ?`, id).Scan(&label, &old); err != nil {
		return "", err
	}
	s, err := freeSlug(ctx, q, slugify(label), id)
	if err != nil || s == old {
		return s, err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM repo_slugs WHERE slug = ?`, s); err != nil {
		return "", err
	}
	if _, err := q.ExecContext(ctx, `UPDATE repos SET slug = ? WHERE id = ?`, s, id); err != nil {
		return "", err
	}
	if old != "" && old != s {
		if _, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO repo_slugs (slug, repo_id) VALUES (?, ?)`, old, id); err != nil {
			return "", err
		}
	}
	return s, nil
}

// backfillSlugs gives every repo without a slug one, oldest first so the
// first copy of a name keeps the plain slug.
func backfillSlugs(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id FROM repos WHERE slug = '' ORDER BY id`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if _, err := setSlug(ctx, db, id); err != nil {
			return err
		}
	}
	return nil
}

// resolveRepoRef finds the project a URL segment names: its slug, a slug it
// had, or (links from before slugs) its numeric id, following merges.
// canonical is the project's slug now; callers redirect when it differs.
func (s *Server) resolveRepoRef(ctx context.Context, ref string) (id int64, canonical string, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT id, slug FROM repos WHERE slug = ?`, ref).Scan(&id, &canonical)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, canonical, err
	}
	err = s.DB.QueryRowContext(ctx, `SELECT r.id, r.slug FROM repo_slugs a JOIN repos r ON r.id = a.repo_id WHERE a.slug = ?`, ref).Scan(&id, &canonical)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, canonical, err
	}
	n, perr := strconv.ParseInt(ref, 10, 64)
	if perr != nil {
		return 0, "", nil
	}
	for range 32 { // a merged repo's target may itself have been merged
		err = s.DB.QueryRowContext(ctx, `SELECT id, slug FROM repos WHERE id = ?`, n).Scan(&id, &canonical)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return id, canonical, err
		}
		if s.DB.QueryRowContext(ctx, `SELECT target FROM repo_merges WHERE merged = ? ORDER BY at DESC, id DESC LIMIT 1`, n).Scan(&n) != nil {
			break
		}
	}
	return 0, "", nil
}

// repoFromPath resolves the {repo} path segment, redirecting to the
// project's current URL when it was named some other way. ok is false when
// the response has been written.
func (s *Server) repoFromPath(w http.ResponseWriter, r *http.Request) (id int64, ok bool) {
	ref := r.PathValue("repo")
	id, slug, err := s.resolveRepoRef(r.Context(), ref)
	if err != nil {
		s.fail(w, err)
		return 0, false
	}
	// 404, not 403: whether the repo exists is not the viewer's to know.
	if id == 0 || !s.repoVisible(r.Context(), id) {
		http.NotFound(w, r)
		return 0, false
	}
	if slug != ref && r.Method == http.MethodGet {
		u := *r.URL
		u.Path = strings.Replace(u.Path, "/"+ref, "/"+url.PathEscape(slug), 1)
		http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
		return 0, false
	}
	return id, true
}

// renameRepo sets the project's name. An empty name goes back to the
// automatic one (its first copy's).
func (s *Server) renameRepo(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	if !s.canManageRepo(r.Context(), id) {
		http.Error(w, "Other people use this project too; ask an admin.", http.StatusForbidden)
		return
	}
	title := strings.TrimSpace(r.FormValue("name"))
	if len(title) > 200 {
		title = title[:200]
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer tx.Rollback()
	var auto string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM repos WHERE id = ?`, id).Scan(&auto); err != nil {
		s.fail(w, err)
		return
	}
	if title == auto {
		title = ""
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET title = ? WHERE id = ?`, title, id); err != nil {
		s.fail(w, err)
		return
	}
	slug, err := setSlug(ctx, tx, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/repos/"+url.PathEscape(slug)+"?flash=Renamed", http.StatusSeeOther)
}

// repoLabels maps every repo's id to its shown name and slug.
func (s *Server) repoLabels(ctx context.Context) (map[int64]repoLabel, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, `+repoLabelSQL+`, slug FROM repos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]repoLabel{}
	for rows.Next() {
		var id int64
		var l repoLabel
		if err := rows.Scan(&id, &l.Name, &l.Slug); err != nil {
			return nil, err
		}
		out[id] = l
	}
	return out, rows.Err()
}

type repoLabel struct{ Name, Slug string }

// archiveRepo archives the project (archive=1) or brings it back
// (archive=0). Archived projects leave the dashboard, except under the
// Archived filter, and raise no attention items.
func (s *Server) archiveRepo(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	if !s.canManageRepo(r.Context(), id) {
		http.Error(w, "Other people use this project too; ask an admin.", http.StatusForbidden)
		return
	}
	var at int64
	flash := "Unarchived"
	if r.FormValue("archive") == "1" {
		at, flash = time.Now().Unix(), "Archived"
	}
	var slug string
	if err := s.DB.QueryRowContext(r.Context(), `UPDATE repos SET archived_at = ? WHERE id = ? RETURNING slug`, at, id).Scan(&slug); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/repos/"+url.PathEscape(slug)+"?flash="+flash, http.StatusSeeOther)
}
