package server

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/stray/internal/proto"
	"github.com/Jacob-Rose/stray/internal/update"
)

const maxBody = 8 << 20 // 8 MiB decompressed

func decodeBody(r *http.Request, v any) error {
	var rd io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return err
		}
		defer zr.Close()
		rd = zr
	}
	return json.NewDecoder(io.LimitReader(rd, maxBody)).Decode(v)
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req proto.EnrollRequest
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	ctx := r.Context()
	now := time.Now().Unix()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	// The device belongs to the user the code was made for.
	var owner int64
	err = tx.QueryRowContext(ctx, `UPDATE enroll_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?
		AND user_id IN (SELECT id FROM users WHERE disabled_at IS NULL) RETURNING user_id`,
		now, hashToken(normalizeCode(req.Code)), now).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err != nil {
		httpError(w, http.StatusForbidden, "invalid or expired enrollment code")
		return
	}
	id, tok := "d_"+randomToken(8), "stray_d_"+randomToken(32)
	name := req.DeviceName
	if name == "" {
		name = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices (id, name, os, arch, agent_version, token_hash, created_at, last_seen, user_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, name, req.OS, req.Arch, req.AgentVersion, hashToken(tok), now, now, owner); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.Log.Info("device enrolled", "device", id, "name", name, "os", req.OS)
	s.Hub.NotifyUI()
	writeJSON(w, http.StatusOK, proto.EnrollResponse{DeviceID: id, DeviceToken: tok})
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	var req proto.IngestRequest
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	dev := deviceID(r)
	now := time.Now().Unix()
	skew := int64(0)
	if req.SentAt > 0 {
		skew = now - req.SentAt
	}
	sort.Slice(req.Items, func(i, j int) bool { return req.Items[i].Seq < req.Items[j].Seq })

	ack, changed, err := s.ingest(r, dev, skew, req.Items)
	if err != nil {
		s.Log.Error("ingest", "device", dev, "err", err)
		httpError(w, http.StatusInternalServerError, "ingest failed")
		return
	}
	_, _ = s.DB.ExecContext(r.Context(), `UPDATE devices SET last_seen = ?, skew_s = ? WHERE id = ?`, now, skew, dev)
	if changed {
		s.Changed()
	}
	writeJSON(w, http.StatusOK, proto.IngestResponse{AckSeq: ack})
}

// ingest applies items in seq order inside one transaction. Items older than
// what the server has (by seq) are acknowledged but ignored, so retries and
// duplicates are harmless.
func (s *Server) ingest(r *http.Request, dev string, skew int64, items []proto.IngestItem) (int64, bool, error) {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	var ack int64
	changed := false
	for _, it := range items {
		ack = max(ack, it.Seq)
		switch it.Type {
		case proto.ItemCheckout:
			if it.Snapshot == nil {
				continue
			}
			if err := it.Snapshot.Validate(); err != nil {
				s.Log.Warn("rejected snapshot", "device", dev, "err", err)
				continue // ack it anyway: resending the same invalid data won't help
			}
			c, err := applySnapshot(ctx, tx, dev, it.Seq, skew, it.StateHash, it.Snapshot)
			if err != nil {
				return 0, false, fmt.Errorf("snapshot %s: %w", it.Snapshot.CheckoutKey, err)
			}
			changed = changed || c
		case proto.ItemRepoRefs:
			if it.RepoRefs == nil {
				continue
			}
			b, _ := json.Marshal(it.RepoRefs.Branches)
			rm, _ := json.Marshal(it.RepoRefs.Remotes)
			gr, _ := json.Marshal(capGraph(it.RepoRefs.Graph))
			fetched := it.RepoRefs.FetchedAt
			if fetched != 0 {
				fetched += skew
			}
			// graph_at: when a graph last came (agents that send graphs
			// always include one, [] for no commits).
			graphAt := int64(0)
			if it.RepoRefs.Graph != nil {
				graphAt = time.Now().Unix()
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO repo_refs (device_id, checkout_key, branches, remotes, graph, graph_at, fetched_at, last_seq, observed_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(device_id, checkout_key) DO UPDATE SET branches = excluded.branches, remotes = excluded.remotes,
					graph = excluded.graph, graph_at = MAX(excluded.graph_at, repo_refs.graph_at), fetched_at = excluded.fetched_at,
					last_seq = excluded.last_seq, observed_at = excluded.observed_at
				WHERE excluded.last_seq > repo_refs.last_seq`,
				dev, it.RepoRefs.CheckoutKey, string(b), string(rm), string(gr), graphAt, fetched, it.Seq, it.RepoRefs.ObservedAt+skew)
			if err != nil {
				return 0, false, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
			}
		case proto.ItemTombstone:
			if it.Tombstone == nil {
				continue
			}
			status := "deleted"
			if it.Tombstone.Reason == proto.TombVolumeOffline {
				status = "offline"
			}
			res, err := tx.ExecContext(ctx, `UPDATE checkouts SET status = ?, landed = ?, gone = ?, last_seq = ?, updated_at = ?
				WHERE device_id = ? AND key = ? AND last_seq < ?`,
				status, it.Tombstone.Landed, it.Tombstone.Gone, it.Seq, time.Now().Unix(), dev, it.Tombstone.CheckoutKey, it.Seq)
			if err != nil {
				return 0, false, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
				ev := "status → " + status
				if it.Tombstone.Landed {
					ev += " (its branch landed on the default branch)"
				}
				_ = addEvent(ctx, tx, dev, it.Tombstone.CheckoutKey, ev)
			}
		}
	}
	return ack, changed, tx.Commit()
}

func (s *Server) handleReconcile(w http.ResponseWriter, r *http.Request) {
	var req proto.ReconcileRequest
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	dev := deviceID(r)
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT key, state_hash, status FROM checkouts WHERE device_id = ?`, dev)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	server := map[string][2]string{}
	for rows.Next() {
		var k, h, st string
		if err := rows.Scan(&k, &h, &st); err != nil {
			rows.Close()
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		server[k] = [2]string{h, st}
	}
	rows.Close()

	resp := proto.ReconcileResponse{Want: []string{}, UnknownToDevice: []string{}}
	agentHas := map[string]bool{}
	for _, c := range req.Checkouts {
		agentHas[c.Key] = true
		sv, ok := server[c.Key]
		if !ok || sv[0] != c.StateHash || sv[1] == "deleted" {
			resp.Want = append(resp.Want, c.Key)
		}
	}
	for k, sv := range server {
		if !agentHas[k] && sv[1] == "live" {
			resp.UnknownToDevice = append(resp.UnknownToDevice, k)
		}
	}
	// Copies whose commit graph never arrived (sent before this server kept
	// graphs): an agent that sends graphs sends one with the copy's refs.
	for _, k := range s.graphsWanted(ctx, dev) {
		if agentHas[k] && !slices.Contains(resp.Want, k) {
			resp.Want = append(resp.Want, k)
		}
	}
	// Copies on a shared drive that another device has reported since.
	outdated, err := s.sharedOutdated(ctx, dev)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, k := range outdated {
		if agentHas[k] && !slices.Contains(resp.Want, k) {
			resp.Want = append(resp.Want, k)
		}
	}
	if len(resp.UnknownToDevice) > 0 {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err == nil {
			for _, k := range resp.UnknownToDevice {
				_, _ = tx.ExecContext(ctx, `UPDATE checkouts SET status = 'deleted', updated_at = ? WHERE device_id = ? AND key = ?`,
					time.Now().Unix(), dev, k)
				_ = addEvent(ctx, tx, dev, k, "no longer reported by device")
			}
			_ = tx.Commit()
			s.Changed()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req proto.HeartbeatRequest
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	now := time.Now().Unix()
	skew := int64(0)
	if req.SentAt > 0 {
		skew = now - req.SentAt
	}
	var prev int64
	var version string
	_ = s.DB.QueryRowContext(r.Context(), `SELECT last_seen, agent_version FROM devices WHERE id = ?`, deviceID(r)).Scan(&prev, &version)
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE devices SET last_seen = ?, skew_s = ?, agent_version = ?, queue_depth = ? WHERE id = ?`,
		now, skew, req.AgentVersion, req.QueueDepth, deviceID(r)); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if now-prev > int64(StaleAfter/time.Second) || version != req.AgentVersion {
		s.Changed() // device came back from stale, or was updated
	}
	// The namespaces of the device's own user, not everyone's.
	var owner int64
	_ = s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(user_id, 0) FROM devices WHERE id = ?`, deviceID(r)).Scan(&owner)
	owners, err := s.userOwners(withViewer(r.Context(), &User{ID: owner, Role: RoleMember}))
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, proto.HeartbeatResponse{ServerTime: now, MinSchema: proto.SchemaVersion - 1, Owners: owners})
}

// userOwners lists the user's own namespaces as lowercase "host/owner": each
// forge account's login and the other owners opted in for it, under the
// forge's host and every alias of it. Agents use it to pick which submodules
// to track.
func (s *Server) userOwners(ctx context.Context) ([]string, error) {
	accs, err := s.forgeAccounts(ctx)
	if err != nil {
		return nil, err
	}
	aliases, err := s.forgeAliases(ctx)
	if err != nil {
		return nil, err
	}
	owners, err := s.forgeOwners(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range accs {
		var names []string
		if a.Username != "" {
			names = append(names, strings.ToLower(a.Username))
		}
		for _, o := range owners[a.ID] {
			if o.Include {
				names = append(names, strings.ToLower(o.Name))
			}
		}
		hosts := []string{a.Host}
		for _, al := range aliases[a.ID] {
			hosts = append(hosts, al.Host)
		}
		for _, h := range hosts {
			for _, n := range names {
				k := strings.ToLower(h) + "/" + n
				if h != "" && !seen[k] {
					seen[k] = true
					out = append(out, k)
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// handleEvents long-polls for rescan hints. Doubles as a liveness signal.
// When the server stops, the poll ends like one that timed out.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	wait = min(max(wait, 1), 120)
	dev := deviceID(r)
	_, _ = s.DB.ExecContext(r.Context(), `UPDATE devices SET last_seen = ? WHERE id = ?`, time.Now().Unix(), dev)
	ctx, cancel := s.life.bind(r.Context(), 0)
	defer cancel()
	h := s.Hub.WaitHint(ctx, dev, time.Duration(wait)*time.Second)
	if h == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func httpError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// graphsWantedEvery is how often the server asks for one copy's missing
// commit graph again (a repo with no commits, on an agent from before
// graphs were always sent, never sends one).
const graphsWantedEvery = 6 * 3600

// graphsWanted lists this device's main checkouts whose commit graph the
// server never received, if its agent sends graphs, and notes the asking.
func (s *Server) graphsWanted(ctx context.Context, dev string) []string {
	var ver string
	_ = s.DB.QueryRowContext(ctx, `SELECT agent_version FROM devices WHERE id = ?`, dev).Scan(&ver)
	if !sendsGraphs(ver) {
		return nil
	}
	now := time.Now().Unix()
	rows, err := s.DB.QueryContext(ctx, `SELECT r.checkout_key FROM repo_refs r
		JOIN checkouts c ON c.device_id = r.device_id AND c.key = r.checkout_key AND c.status = 'live'
		WHERE r.device_id = ? AND r.graph_at = 0 AND r.graph_asked_at < ?`, dev, now-graphsWantedEvery)
	if err != nil {
		return nil
	}
	var keys []string
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil {
			keys = append(keys, k)
		}
	}
	rows.Close()
	for _, k := range keys {
		_, _ = s.DB.ExecContext(ctx, `UPDATE repo_refs SET graph_asked_at = ? WHERE device_id = ? AND checkout_key = ?`, now, dev, k)
	}
	return keys
}

// sendsGraphs reports whether an agent of this version sends commit graphs
// (v0.3.4 and later; development builds do too).
func sendsGraphs(version string) bool {
	if version == "" {
		return false
	}
	if !update.IsRelease(version) {
		return true
	}
	return !update.Newer("v0.3.4", version)
}
