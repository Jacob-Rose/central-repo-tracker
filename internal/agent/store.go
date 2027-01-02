package agent

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Jacob-Rose/stray/internal/proto"
)

// Store is the agent's local SQLite database. It holds configuration, the
// path→key mapping, last-sent state per checkout, and the outbox.
type Store struct {
	db  *sql.DB
	dir string
}

const storeSchema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS roots (
	path        TEXT PRIMARY KEY,
	privacy     TEXT NOT NULL,
	volume_uuid TEXT NOT NULL DEFAULT '',
	volume_root TEXT NOT NULL DEFAULT '',
	added_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS overrides (path TEXT PRIMARY KEY, privacy TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS checkouts (
	key           TEXT PRIMARY KEY,
	locator       TEXT NOT NULL UNIQUE,
	path          TEXT NOT NULL,
	status        TEXT NOT NULL DEFAULT 'live',
	last_hash     TEXT NOT NULL DEFAULT '',
	last_snapshot TEXT NOT NULL DEFAULT '',
	dirty_since   INTEGER NOT NULL DEFAULT 0,
	root_commits  TEXT NOT NULL DEFAULT '',
	first_seen    INTEGER NOT NULL,
	last_seen     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS file_ages (
	checkout_key TEXT NOT NULL,
	path         TEXT NOT NULL,
	first_seen   INTEGER NOT NULL,
	PRIMARY KEY (checkout_key, path)
);
CREATE TABLE IF NOT EXISTS worktree_work ( -- see landed.go
	checkout_key TEXT PRIMARY KEY,
	files        TEXT NOT NULL,
	lost         TEXT NOT NULL DEFAULT '',
	parent_key   TEXT NOT NULL DEFAULT '',
	lost_at      INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS outbox (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	item_key   TEXT NOT NULL UNIQUE,
	payload    TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
`

// HomeDir is where the agent keeps its state. STRAY_HOME overrides it.
func HomeDir() (string, error) {
	if h := os.Getenv("STRAY_HOME"); h != "" {
		return h, nil
	}
	if old := oldState(); old != "" {
		return old, nil
	}
	return stateDir(stateFolder)
}

func stateDir(name string) (string, error) {
	switch runtime.GOOS {
	case "linux", "freebsd", "openbsd", "netbsd":
		if x := os.Getenv("XDG_STATE_HOME"); x != "" {
			return filepath.Join(x, name), nil
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(h, ".local", "state", name), nil
	default: // macOS: ~/Library/Application Support, Windows: %AppData%
		d, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(d, name), nil
	}
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dir, dbFile) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; the agent is a single process
	if _, err := db.Exec(storeSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("agent db schema: %w", err)
	}
	s := &Store{db: db, dir: dir}
	if err := s.raiseDefaultPrivacy(); err != nil {
		db.Close()
		return nil, fmt.Errorf("agent db upgrade: %w", err)
	}
	return s, nil
}

// raiseDefaultPrivacy moves the roots of an agent from when the default level
// was meta to the current default, once: a root doesn't record whether its
// level was chosen. Levels set since, and overrides (always chosen), stay.
func (s *Store) raiseDefaultPrivacy() error {
	const done = "default_privacy"
	if s.Get(done) != "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Claims the upgrade, in case another process just did it.
	res, err := tx.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO NOTHING`, done, proto.DefaultPrivacy.String())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE roots SET privacy = ? WHERE privacy = ?`, proto.DefaultPrivacy.String(), proto.PrivacyMeta.String()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// Configuration changes made by the CLI (roots, overrides, config keys) reach a
// running daemon through a signal file: the CLI rewrites it, the daemon watches
// its directory (fsnotify, so no polling) and rescans with the new settings.
// It sits in its own directory so the database's constant writes don't wake
// the watcher.
const (
	signalDir     = "signals"
	configChanged = "config-changed"
)

// SignalDir is the directory the daemon watches for signals from the CLI.
func (s *Store) SignalDir() string { return filepath.Join(s.dir, signalDir) }

// ConfigChanged tells a running daemon to reload its settings and rescan.
// Best effort: with no daemon running, nothing is listening and that's fine.
func (s *Store) ConfigChanged() {
	d := s.SignalDir()
	if os.MkdirAll(d, 0o700) != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(d, configChanged), []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0o600)
}

// --- meta ---

func (s *Store) Get(k string) string {
	var v string
	_ = s.db.QueryRow(`SELECT v FROM meta WHERE k = ?`, k).Scan(&v)
	return v
}

func (s *Store) Set(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

func (s *Store) Unset(k string) error {
	_, err := s.db.Exec(`DELETE FROM meta WHERE k = ?`, k)
	return err
}

// Owners are the user's forge namespaces ("host/owner"), as the server last
// sent them. Submodules under one are tracked like any other checkout.
func (s *Store) Owners() []string {
	v := s.Get("owners")
	if v == "" {
		return nil
	}
	return strings.Split(v, "\n")
}

// SetOwners saves the owners list and reports whether it changed.
func (s *Store) SetOwners(owners []string) (bool, error) {
	v := strings.Join(owners, "\n")
	if v == s.Get("owners") {
		return false, nil
	}
	if v == "" {
		return true, s.Unset("owners")
	}
	return true, s.Set("owners", v)
}

// --- roots and overrides ---

type Root struct {
	Path       string
	Privacy    proto.PrivacyLevel
	VolumeUUID string // set when the root lives on a removable volume
	VolumeRoot string // mount point of that volume
}

func (s *Store) AddRoot(r Root) error {
	_, err := s.db.Exec(`INSERT INTO roots (path, privacy, volume_uuid, volume_root, added_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET privacy = excluded.privacy, volume_uuid = excluded.volume_uuid, volume_root = excluded.volume_root`,
		r.Path, r.Privacy.String(), r.VolumeUUID, r.VolumeRoot, time.Now().Unix())
	if err == nil {
		s.ConfigChanged()
	}
	return err
}

// SetRootPrivacy changes the level of a root, if it still is one.
func (s *Store) SetRootPrivacy(path string, p proto.PrivacyLevel) error {
	_, err := s.db.Exec(`UPDATE roots SET privacy = ? WHERE path = ?`, p.String(), path)
	if err == nil {
		s.ConfigChanged()
	}
	return err
}

func (s *Store) RemoveRoot(path string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM roots WHERE path = ?`, path)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.ConfigChanged()
	}
	return n > 0, nil
}

func (s *Store) Roots() ([]Root, error) {
	rows, err := s.db.Query(`SELECT path, privacy, volume_uuid, volume_root FROM roots ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []Root
	for rows.Next() {
		var r Root
		var p string
		if err := rows.Scan(&r.Path, &p, &r.VolumeUUID, &r.VolumeRoot); err != nil {
			return nil, err
		}
		r.Privacy, _ = proto.ParsePrivacyLevel(p)
		rs = append(rs, r)
	}
	return rs, rows.Err()
}

func (s *Store) SetOverride(path string, p proto.PrivacyLevel) error {
	_, err := s.db.Exec(`INSERT INTO overrides (path, privacy) VALUES (?, ?)
		ON CONFLICT(path) DO UPDATE SET privacy = excluded.privacy`, path, p.String())
	if err == nil {
		s.ConfigChanged()
	}
	return err
}

// RemoveOverride makes path follow the folder it is in again.
func (s *Store) RemoveOverride(path string) error {
	_, err := s.db.Exec(`DELETE FROM overrides WHERE path = ?`, path)
	if err == nil {
		s.ConfigChanged()
	}
	return err
}

func (s *Store) Overrides() (map[string]proto.PrivacyLevel, error) {
	rows, err := s.db.Query(`SELECT path, privacy FROM overrides`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]proto.PrivacyLevel{}
	for rows.Next() {
		var path, p string
		if err := rows.Scan(&path, &p); err != nil {
			return nil, err
		}
		m[path], _ = proto.ParsePrivacyLevel(p)
	}
	return m, rows.Err()
}

// --- checkouts ---

type CheckoutRow struct {
	Key          string
	Locator      string
	Path         string
	Status       string // live|offline|deleted
	LastHash     string
	LastSnapshot string
	DirtySince   int64
	RootCommits  []string
}

func newKey() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "c_" + hex.EncodeToString(b)
}

// CheckoutFor returns the row for a locator, creating it (with a fresh random
// key) on first sight.
func (s *Store) CheckoutFor(locator, path string) (*CheckoutRow, error) {
	now := time.Now().Unix()
	r, err := s.checkoutBy(`locator = ?`, locator)
	if errors.Is(err, sql.ErrNoRows) {
		key := newKey()
		if _, err := s.db.Exec(`INSERT INTO checkouts (key, locator, path, first_seen, last_seen) VALUES (?, ?, ?, ?, ?)`,
			key, locator, path, now, now); err != nil {
			return nil, err
		}
		return &CheckoutRow{Key: key, Locator: locator, Path: path, Status: "live"}, nil
	}
	if err != nil {
		return nil, err
	}
	if r.Path != path || r.Status != "live" {
		if _, err := s.db.Exec(`UPDATE checkouts SET path = ?, status = 'live' WHERE key = ?`, path, r.Key); err != nil {
			return nil, err
		}
		r.Path, r.Status = path, "live"
	}
	return r, nil
}

func (s *Store) Checkout(key string) (*CheckoutRow, error) { return s.checkoutBy(`key = ?`, key) }

func (s *Store) checkoutBy(where string, arg any) (*CheckoutRow, error) {
	var r CheckoutRow
	var roots string
	err := s.db.QueryRow(`SELECT key, locator, path, status, last_hash, last_snapshot, dirty_since, root_commits
		FROM checkouts WHERE `+where, arg).Scan(&r.Key, &r.Locator, &r.Path, &r.Status, &r.LastHash, &r.LastSnapshot, &r.DirtySince, &roots)
	if err != nil {
		return nil, err
	}
	if roots != "" {
		r.RootCommits = strings.Split(roots, ",")
	}
	return &r, nil
}

func (s *Store) Checkouts() ([]CheckoutRow, error) {
	rows, err := s.db.Query(`SELECT key, locator, path, status, last_hash, last_snapshot, dirty_since, root_commits
		FROM checkouts WHERE status != 'deleted' ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckoutRow
	for rows.Next() {
		var r CheckoutRow
		var roots string
		if err := rows.Scan(&r.Key, &r.Locator, &r.Path, &r.Status, &r.LastHash, &r.LastSnapshot, &r.DirtySince, &roots); err != nil {
			return nil, err
		}
		if roots != "" {
			r.RootCommits = strings.Split(roots, ",")
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) SetRootCommits(key string, roots []string) error {
	_, err := s.db.Exec(`UPDATE checkouts SET root_commits = ? WHERE key = ?`, strings.Join(roots, ","), key)
	return err
}

func (s *Store) SetStatus(key, status string) error {
	_, err := s.db.Exec(`UPDATE checkouts SET status = ? WHERE key = ?`, status, key)
	return err
}

// ClearHash forgets the last-sent hash so the next collection is re-sent.
func (s *Store) ClearHash(key string) error {
	_, err := s.db.Exec(`UPDATE checkouts SET last_hash = '' WHERE key = ?`, key)
	return err
}

// ClearAllHashes forces every checkout to be re-sent (e.g. after enrolling).
func (s *Store) ClearAllHashes() error {
	_, err := s.db.Exec(`UPDATE checkouts SET last_hash = ''`)
	return err
}

func (s *Store) DeleteCheckout(key string) error {
	if _, err := s.db.Exec(`DELETE FROM file_ages WHERE checkout_key = ?`, key); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM checkouts WHERE key = ?`, key)
	return err
}

// --- dirty bookkeeping ---

// UpdateDirty records which paths are dirty now and returns the per-file
// first-seen times plus the checkout's dirty_since. fallback(path) supplies a
// first-seen time for newly dirty paths (typically min(now, file mtime)).
func (s *Store) UpdateDirty(key string, paths []string, fallback func(string) int64) (map[string]int64, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	existing := map[string]int64{}
	rows, err := tx.Query(`SELECT path, first_seen FROM file_ages WHERE checkout_key = ?`, key)
	if err != nil {
		return nil, 0, err
	}
	for rows.Next() {
		var p string
		var t int64
		if err := rows.Scan(&p, &t); err != nil {
			rows.Close()
			return nil, 0, err
		}
		existing[p] = t
	}
	rows.Close()

	now := map[string]int64{}
	var since int64
	for _, p := range paths {
		t, ok := existing[p]
		if !ok {
			t = fallback(p)
			if _, err := tx.Exec(`INSERT INTO file_ages (checkout_key, path, first_seen) VALUES (?, ?, ?)`, key, p, t); err != nil {
				return nil, 0, err
			}
		}
		now[p] = t
		if since == 0 || t < since {
			since = t
		}
	}
	for p := range existing {
		if _, still := now[p]; !still {
			if _, err := tx.Exec(`DELETE FROM file_ages WHERE checkout_key = ? AND path = ?`, key, p); err != nil {
				return nil, 0, err
			}
		}
	}
	// dirty_since never moves later while the checkout stays dirty.
	var prev int64
	_ = tx.QueryRow(`SELECT dirty_since FROM checkouts WHERE key = ?`, key).Scan(&prev)
	if since != 0 && prev != 0 && prev < since {
		since = prev
	}
	if _, err := tx.Exec(`UPDATE checkouts SET dirty_since = ?, last_seen = ? WHERE key = ?`, since, time.Now().Unix(), key); err != nil {
		return nil, 0, err
	}
	return now, since, tx.Commit()
}

// --- outbox ---

type OutboxItem struct {
	Seq     int64
	ItemKey string
	Item    proto.IngestItem
}

// Enqueue replaces any unsent item with the same key, giving it a new seq.
// For checkout snapshots it also records the hash and snapshot as last-sent.
func (s *Store) Enqueue(itemKey string, item proto.IngestItem) error {
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM outbox WHERE item_key = ?`, itemKey); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO outbox (item_key, payload, created_at) VALUES (?, ?, ?)`,
		itemKey, string(payload), time.Now().Unix()); err != nil {
		return err
	}
	if item.Type == proto.ItemCheckout && item.Snapshot != nil {
		snap, _ := json.Marshal(item.Snapshot)
		if _, err := tx.Exec(`UPDATE checkouts SET last_hash = ?, last_snapshot = ? WHERE key = ?`,
			item.StateHash, string(snap), item.Snapshot.CheckoutKey); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Pending returns up to limit outbox items in seq order, with Seq filled in.
func (s *Store) Pending(limit int) ([]OutboxItem, error) {
	rows, err := s.db.Query(`SELECT seq, item_key, payload FROM outbox ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxItem
	for rows.Next() {
		var it OutboxItem
		var payload string
		if err := rows.Scan(&it.Seq, &it.ItemKey, &payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &it.Item); err != nil {
			return nil, err
		}
		it.Item.Seq = it.Seq
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) Ack(seq int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE seq <= ?`, seq)
	return err
}

func (s *Store) QueueDepth() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&n)
	return n
}
