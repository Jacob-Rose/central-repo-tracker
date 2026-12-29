package proto

// Endpoints (all under the server base URL, bearer device token, JSON, gzip ok).
const (
	PathEnroll    = "/v1/enroll"
	PathIngest    = "/v1/ingest"
	PathReconcile = "/v1/reconcile"
	PathHeartbeat = "/v1/heartbeat"
	PathEvents    = "/v1/agent/events" // long-poll/SSE: server → agent "rescan" hints only
)

// --- enroll ---

type EnrollRequest struct {
	Code       string `json:"code"` // short-lived code shown in the UI
	DeviceName string `json:"device_name"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	// AgentVersion is recorded at once, so a device that enrolls but never
	// checks in still shows which build it runs. Older agents leave it empty.
	AgentVersion string `json:"agent_version,omitempty"`
}

type EnrollResponse struct {
	DeviceID    string `json:"device_id"`
	DeviceToken string `json:"device_token"` // shown once; stored only in the agent DB
}

// --- ingest ---

type ItemType string

const (
	ItemCheckout  ItemType = "checkout"
	ItemRepoRefs  ItemType = "repo_refs"
	ItemTombstone ItemType = "tombstone"
)

type IngestRequest struct {
	DeviceID string       `json:"device_id"`
	SentAt   int64        `json:"sent_at"`
	Items    []IngestItem `json:"items"`
}

// IngestItem carries exactly one of Snapshot, RepoRefs or Tombstone, matching Type.
// Seq is strictly increasing per device; the server applies an item only if it is
// newer than what it already has for that checkout, so retries are harmless.
type IngestItem struct {
	Seq       int64      `json:"seq"`
	Type      ItemType   `json:"type"`
	StateHash string     `json:"state_hash,omitempty"`
	Snapshot  *Snapshot  `json:"snapshot,omitempty"`
	RepoRefs  *RepoRefs  `json:"repo_refs,omitempty"`
	Tombstone *Tombstone `json:"tombstone,omitempty"`
}

type IngestResponse struct {
	AckSeq int64 `json:"ack_seq"` // agent deletes outbox rows with seq <= AckSeq
}

// RepoRefs is sent once per repo (from its main checkout), not per worktree.
type RepoRefs struct {
	CheckoutKey string       `json:"checkout_key"` // the main checkout
	Branches    []Branch     `json:"branches"`
	Remotes     []RemoteInfo `json:"remotes,omitempty"`    // sorted by name
	FetchedAt   int64        `json:"fetched_at,omitempty"` // last git fetch of any remote (FETCH_HEAD)
	ObservedAt  int64        `json:"observed_at"`
	// Graph is the repo's newest commits across HEAD, its branches and its
	// remote-tracking refs, newest first, for drawing its commit graph. At
	// most MaxGraphCommits. Always present ([] for no commits) from agents
	// that send graphs; absent from older ones.
	Graph []GraphCommit `json:"graph"`
}

// GraphCommit is one commit of RepoRefs.Graph. Subject is sent only at
// PrivacyPaths and above; at PrivacyMeta the graph is shape, SHAs and times.
type GraphCommit struct {
	OID     string   `json:"oid"`
	Parents []string `json:"parents,omitempty"`
	At      int64    `json:"at"` // committer time
	Subject string   `json:"subject,omitempty"`
}

const (
	// MaxGraphCommits bounds RepoRefs.Graph.
	MaxGraphCommits = 150
	// MaxGraphSubject bounds GraphCommit.Subject, in bytes.
	MaxGraphSubject = 120
)

// RemoteInfo is one configured remote as this device last saw it.
type RemoteInfo struct {
	Name      string `json:"name"`
	URL       string `json:"url,omitempty"`        // normalized host/owner/name; empty if unparseable
	UpdatedAt int64  `json:"updated_at,omitempty"` // last time any refs/remotes/<name>/* changed (fetch or push)
	// Heads are the remote's branch tips as of that fetch or push (its
	// remote-tracking refs), so the server can compare remotes that no
	// connected forge covers. At most MaxRemoteHeads.
	Heads map[string]string `json:"heads,omitempty"`
}

// MaxRemoteHeads bounds RemoteInfo.Heads.
const MaxRemoteHeads = 500

// BranchRemote is a local branch's position relative to the same-named branch
// on one remote, from the device's remote-tracking refs. Pushing updates those
// refs, so "ahead" means commits this device has not pushed to that remote.
type BranchRemote struct {
	Remote string `json:"remote"`
	Ahead  int    `json:"ahead,omitempty"`
	Behind int    `json:"behind,omitempty"`
}

type Branch struct {
	Name         string `json:"name"`
	OID          string `json:"oid"`
	Upstream     string `json:"upstream,omitempty"`
	Ahead        int    `json:"ahead,omitempty"`
	Behind       int    `json:"behind,omitempty"`
	UpstreamGone bool   `json:"upstream_gone,omitempty"`
	CommittedAt  int64  `json:"committed_at,omitempty"`
	// OnRemotes lists every remote that has a branch of the same name.
	// A remote missing from the list doesn't have this branch at all.
	OnRemotes []BranchRemote `json:"on_remotes,omitempty"`
	// Base is where this branch left the default branch, as of the last
	// fetch. Nil for the default branch itself, without a remote default
	// branch, and from agents that don't send it.
	Base *BranchBase `json:"base,omitempty"`
}

// BranchBase is a branch's merge-base with the remote's default branch.
type BranchBase struct {
	Branch string `json:"branch"` // the default branch, e.g. "main"
	OID    string `json:"oid"`    // merge-base commit
	Ahead  int    `json:"ahead"`  // commits on the branch since then
	Behind int    `json:"behind"` // commits on the default branch since then
}

type TombstoneReason string

const (
	TombDeleted       TombstoneReason = "deleted"
	TombMissing       TombstoneReason = "missing"        // worktree registered but dir gone
	TombVolumeOffline TombstoneReason = "volume_offline" // removable drive unplugged
)

type Tombstone struct {
	CheckoutKey string          `json:"checkout_key"`
	Reason      TombstoneReason `json:"reason"`
	// Landed: a deleted linked worktree's branch, work included, is on the
	// default branch, so the unfinished work in its last snapshot isn't lost.
	Landed bool `json:"landed,omitempty"`
	// Gone: the folder is gone from a drive that is plugged in, so for every
	// device that shares it. Otherwise it may just not be tracked here.
	Gone bool `json:"gone,omitempty"`
}

// --- reconcile (anti-entropy) ---

type ReconcileRequest struct {
	DeviceID  string           `json:"device_id"`
	Checkouts []CheckoutDigest `json:"checkouts"`
}

type CheckoutDigest struct {
	Key       string `json:"key"`
	StateHash string `json:"state_hash"`
}

type ReconcileResponse struct {
	Want            []string `json:"want"`              // resend full snapshots for these
	UnknownToDevice []string `json:"unknown_to_device"` // server will tombstone these
}

// --- heartbeat ---

type HeartbeatRequest struct {
	DeviceID     string   `json:"device_id"`
	SentAt       int64    `json:"sent_at"`
	AgentVersion string   `json:"agent_version"`
	RootsMounted []string `json:"roots_mounted,omitempty"` // root ids, not paths
	QueueDepth   int      `json:"queue_depth"`
}

type HeartbeatResponse struct {
	ServerTime      int64  `json:"server_time"`
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	MinSchema       int    `json:"min_schema"`
	Message         string `json:"message,omitempty"`
	// Owners are the user's own namespaces on their forges, as lowercase
	// "host/owner" (login, opted-in orgs, every host name of the forge).
	// Agents track a repo's submodules when their remote is under one.
	// Empty with no forge connected (or from older servers): agents then
	// go by the superproject's own owner.
	Owners []string `json:"owners,omitempty"`
}

// --- server → agent hint ---

type Hint struct {
	Rescan []string `json:"rescan,omitempty"` // checkout keys; empty + All = everything
	All    bool     `json:"all,omitempty"`
}
