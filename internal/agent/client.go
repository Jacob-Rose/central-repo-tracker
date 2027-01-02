package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

// Client talks to rtd. Every request is outbound; the server never connects in.
type Client struct {
	BaseURL  string
	DeviceID string
	Token    string
	HTTP     *http.Client
}

var ErrNotEnrolled = errors.New("not enrolled: run stray enroll <server-url> <code>")

func ClientFromStore(st *Store) (*Client, error) {
	c := &Client{
		BaseURL:  st.Get("server_url"),
		DeviceID: st.Get("device_id"),
		Token:    st.Get("device_token"),
		HTTP:     &http.Client{Timeout: 30 * time.Second},
	}
	if c.BaseURL == "" || c.Token == "" {
		return nil, ErrNotEnrolled
	}
	return c, nil
}

type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("server returned %d: %s", e.Status, e.Body) }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	var buf bytes.Buffer
	if in != nil {
		zw := gzip.NewWriter(&buf)
		if err := json.NewEncoder(zw).Encode(in); err != nil {
			return err
		}
		zw.Close()
		body = &buf
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.BaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("User-Agent", "rt/"+version.Version)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return &HTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Enroll exchanges a one-time code for a device token and stores it.
func Enroll(ctx context.Context, st *Store, serverURL, code string) (*proto.EnrollResponse, error) {
	host, _ := os.Hostname()
	c := &Client{BaseURL: serverURL, HTTP: &http.Client{Timeout: 30 * time.Second}}
	var resp proto.EnrollResponse
	err := c.do(ctx, http.MethodPost, proto.PathEnroll, proto.EnrollRequest{
		Code: code, DeviceName: host, OS: runtime.GOOS, Arch: runtime.GOARCH, AgentVersion: version.Version,
	}, &resp)
	if err != nil {
		return nil, err
	}
	for k, v := range map[string]string{"server_url": serverURL, "device_id": resp.DeviceID, "device_token": resp.DeviceToken} {
		if err := st.Set(k, v); err != nil {
			return nil, err
		}
	}
	// A new server knows nothing: send everything on the next scan.
	_ = st.ClearAllHashes()
	return &resp, nil
}

// Flush uploads the outbox in batches until it is empty.
func (c *Client) Flush(ctx context.Context, st *Store) (int, error) {
	sent := 0
	for {
		items, err := st.Pending(200)
		if err != nil || len(items) == 0 {
			return sent, err
		}
		req := proto.IngestRequest{DeviceID: c.DeviceID, SentAt: time.Now().Unix()}
		for _, it := range items {
			req.Items = append(req.Items, it.Item)
		}
		var resp proto.IngestResponse
		if err := c.do(ctx, http.MethodPost, proto.PathIngest, req, &resp); err != nil {
			return sent, err
		}
		if err := st.Ack(resp.AckSeq); err != nil {
			return sent, err
		}
		sent += len(items)
		if resp.AckSeq < items[len(items)-1].Seq {
			return sent, fmt.Errorf("server acked %d of batch ending %d", resp.AckSeq, items[len(items)-1].Seq)
		}
	}
}

// Reconcile compares the server's view with ours and re-queues anything the
// server is missing or has wrong. Returns how many items were re-queued.
func (c *Client) Reconcile(ctx context.Context, st *Store) (int, error) {
	keys, err := c.ReconcileKeys(ctx, st)
	return len(keys), err
}

// ReconcileKeys is Reconcile, returning the keys of the checkouts the server
// asked for again. Their refs, and all of a copy shared with other devices,
// go out with their next collection, so the caller should collect them soon.
func (c *Client) ReconcileKeys(ctx context.Context, st *Store) ([]string, error) {
	rows, err := st.Checkouts()
	if err != nil {
		return nil, err
	}
	req := proto.ReconcileRequest{DeviceID: c.DeviceID}
	byKey := map[string]CheckoutRow{}
	for _, r := range rows {
		if r.LastHash == "" && r.Status != "offline" {
			continue // never sent (privacy off, or pending first send)
		}
		byKey[r.Key] = r
		req.Checkouts = append(req.Checkouts, proto.CheckoutDigest{Key: r.Key, StateHash: r.LastHash})
	}
	var resp proto.ReconcileResponse
	if err := c.do(ctx, http.MethodPost, proto.PathReconcile, req, &resp); err != nil {
		return nil, err
	}
	var sent []string
	for _, k := range resp.Want {
		r, ok := byKey[k]
		if !ok || r.LastSnapshot == "" {
			continue
		}
		var snap proto.Snapshot
		if err := json.Unmarshal([]byte(r.LastSnapshot), &snap); err != nil {
			continue
		}
		if snap.SharedKey != "" {
			// Another device may have changed this copy since our last report,
			// so repeating that could be wrong: have it collected afresh.
			if err := st.ClearHash(k); err != nil {
				return sent, err
			}
		} else if err := st.Enqueue("checkout:"+k, proto.IngestItem{Type: proto.ItemCheckout, StateHash: r.LastHash, Snapshot: &snap}); err != nil {
			return sent, err
		}
		_ = st.Unset("refs:" + k) // resend refs on the next scan too
		sent = append(sent, k)
	}
	return sent, nil
}

func (c *Client) Heartbeat(ctx context.Context, st *Store, roots []string) (*proto.HeartbeatResponse, error) {
	var resp proto.HeartbeatResponse
	err := c.do(ctx, http.MethodPost, proto.PathHeartbeat, proto.HeartbeatRequest{
		DeviceID: c.DeviceID, SentAt: time.Now().Unix(), AgentVersion: version.Version,
		RootsMounted: roots, QueueDepth: st.QueueDepth(),
	}, &resp)
	if err == nil {
		if changed, serr := st.SetOwners(resp.Owners); serr == nil && changed {
			st.ConfigChanged() // which submodules count as ours changed: rescan
		}
	}
	return &resp, err
}

// WaitHint long-polls the server for a rescan hint. Returns nil, nil on timeout.
func (c *Client) WaitHint(ctx context.Context) (*proto.Hint, error) {
	hc := &http.Client{Timeout: 90 * time.Second}
	cc := *c
	cc.HTTP = hc
	var h proto.Hint
	err := cc.do(ctx, http.MethodGet, proto.PathEvents+"?wait=60", nil, &h)
	if err != nil {
		return nil, err
	}
	if !h.All && len(h.Rescan) == 0 {
		return nil, nil
	}
	return &h, nil
}

// PostForTest exposes the raw request path for protocol tests.
func PostForTest(c *Client, path string, in, out any) error {
	return c.do(context.Background(), http.MethodPost, path, in, out)
}
