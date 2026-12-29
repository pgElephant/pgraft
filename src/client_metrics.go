package main

// GET /metrics: the state of this member in the Prometheus text format.
//
// A scrape waits for nothing but the raft goroutine, which answers at any
// time.  It is served without a leader, before the store has caught up and
// while the background worker is busy: what only the worker can read, such as
// the size of the store, it reports about twice a second, and a scrape shows
// the last report and its age.
//
// A metric has the name it has in etcd where type, unit and meaning are the
// same, and starts with pgraft_ otherwise.  The values of labels come from
// fixed sets, member IDs and HTTP status codes, never from what a client sent.

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/tracker"
)

const (
	metricsPath        = "/metrics"
	metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

	// otherEndpoint stands for every path that is not served.
	otherEndpoint = "other"
)

// metricsAccess is pgraft.client_api_metrics.  The values are those of
// PGRAFT_METRICS_* in pgraft_client_go.h.
type metricsAccess int

const (
	metricsAuthenticated metricsAccess = iota // like every other request
	metricsPublic                             // without authentication
	metricsOff                                // not served
)

// metricsRoutes returns the endpoint, if there is to be one.
func (s *clientServer) metricsRoutes() []clientRoute {
	if s.cfg.metrics == metricsOff {
		return nil
	}
	return []clientRoute{{method: http.MethodGet, path: metricsPath,
		public: s.cfg.metrics == metricsPublic, handle: s.serveMetrics}}
}

// clientText is what a handler returns to send text instead of JSON.
type clientText struct {
	contentType string
	data        []byte
}

// storeReport is what the worker last said about the store and its own work.
type storeReport struct {
	at             time.Time
	sizeBytes      int64
	quotaBytes     int64
	keys           int64
	leases         int64
	historyEvents  int64
	historyBytes   int64
	oldestRevision int64
	entriesApplied uint64
	applyTimeUs    uint64
}

var lastStoreReport atomic.Pointer[storeReport] // nil before the first

// raftMetrics is the state of raft at one moment.
type raftMetrics struct {
	running   bool // the rest is set only if it is
	status    raft.Status
	learner   bool
	lastIndex uint64
	applied   uint64
	revision  int64
	peers     []peerStat // on the leader only
}

func currentRaftMetrics() raftMetrics {
	node, ok := liveNode()
	if !ok {
		return raftMetrics{}
	}
	m := raftMetrics{status: node.Status()}
	if m.status.ID == 0 {
		return raftMetrics{} // it has just been stopped
	}
	m.running = true
	m.learner = confStateRole(getConfState(), m.status.ID) == roleLearner
	if last, err := raftStorage.LastIndex(); err == nil {
		m.lastIndex = last
	}
	m.applied, m.revision = storePosition(), storeRevision()
	m.peers = collectPeerStats(m.status, time.Now())
	if len(m.peers) > maxClusterSize {
		m.peers = m.peers[:maxClusterSize]
	}
	return m
}

// requestMetrics counts the requests of the client port.
type requestMetrics struct {
	refused atomic.Uint64 // connections
	streams atomic.Int64  // open now

	mu       sync.Mutex
	answered map[requestKey]uint64
	took     map[string]requestTime // by endpoint, streams left out
}

type requestKey struct {
	endpoint string
	status   int
}

type requestTime struct {
	n     uint64
	total time.Duration
}

func (r *requestMetrics) count(endpoint string, status int, took time.Duration, stream bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.answered == nil {
		r.answered = make(map[requestKey]uint64)
		r.took = make(map[string]requestTime)
	}
	r.answered[requestKey{endpoint, status}]++
	if !stream {
		t := r.took[endpoint]
		r.took[endpoint] = requestTime{t.n + 1, t.total + took}
	}
}

// endpoint returns the name under which requests for a path are counted: the
// path without the version prefix if it is served.
func (s *clientServer) endpoint(path string) string {
	if _, ok := s.routes[path]; !ok {
		return otherEndpoint
	}
	for _, prefix := range apiPrefixes {
		if rest, ok := strings.CutPrefix(path, prefix+"/"); ok {
			return "/" + rest
		}
	}
	return path
}

// metricsText builds an answer.  The samples of a metric follow its family.
type metricsText struct {
	bytes.Buffer
	name string
}

func (m *metricsText) family(name, kind, help string) {
	m.name = name
	m.WriteString("# HELP " + name + " " + help + "\n# TYPE " + name + " " + kind + "\n")
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// sample adds a value of the current family.  labels are names and values in
// turn.
func (m *metricsText) sample(value float64, labels ...string) {
	m.suffixed("", value, labels...)
}

func (m *metricsText) suffixed(suffix string, value float64, labels ...string) {
	m.WriteString(m.name + suffix)
	for i := 0; i+1 < len(labels); i += 2 {
		m.WriteByte("{,"[min(i, 1)])
		m.WriteString(labels[i] + `="` + labelEscaper.Replace(labels[i+1]) + `"`)
	}
	if len(labels) > 0 {
		m.WriteByte('}')
	}
	m.WriteString(" " + strconv.FormatFloat(value, 'f', -1, 64) + "\n")
}

func (m *metricsText) gauge(name, help string, value float64) {
	m.family(name, "gauge", help)
	m.sample(value)
}

func (m *metricsText) counter(name, help string, value float64) {
	m.family(name, "counter", help)
	m.sample(value)
}

func oneIf(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (s *clientServer) serveMetrics(context.Context, *clientRequest) (any, error) {
	var m metricsText
	m.raftState(s.raftMetrics())
	m.raftCounters()
	m.store(lastStoreReport.Load(), time.Now())
	m.clientPort(s)
	return clientText{metricsContentType, m.Bytes()}, nil
}

// raftStates are the values of the label state of pgraft_raft_state.
var raftStates = []struct {
	name  string
	state raft.StateType
}{
	{"follower", raft.StateFollower},
	{"pre_candidate", raft.StatePreCandidate},
	{"candidate", raft.StateCandidate},
	{"leader", raft.StateLeader},
}

func (m *metricsText) raftState(r raftMetrics) {
	st := r.status
	m.gauge("etcd_server_has_leader", "Whether this member knows a leader.", oneIf(r.running && st.Lead != 0))
	m.gauge("etcd_server_is_leader", "Whether this member is the leader.", oneIf(r.running && st.RaftState == raft.StateLeader))
	if !r.running {
		return
	}
	m.gauge("etcd_server_is_learner", "Whether this member is a learner.", oneIf(r.learner))
	m.family("pgraft_info", "gauge", "Always 1; the labels describe this member.")
	m.sample(1, "member_id", strconv.FormatUint(st.ID, 10), "version", pgraftVersion)
	m.family("pgraft_raft_state", "gauge", "1 for the state raft is in, 0 for the others.")
	for _, s := range raftStates {
		m.sample(oneIf(st.RaftState == s.state), "state", s.name)
	}
	m.gauge("pgraft_raft_leader_id", "Member ID of the leader, 0 if there is none.", float64(st.Lead))
	m.gauge("pgraft_raft_term", "Current raft term.", float64(st.Term))
	m.gauge("pgraft_raft_last_index", "Index of the last entry in this member's raft log.", float64(r.lastIndex))
	// Gauges in etcd too, in spite of the names.
	m.gauge("etcd_server_proposals_committed_total", "Index of the last raft entry known to be committed.", float64(st.Commit))
	m.gauge("etcd_server_proposals_applied_total", "Index of the last raft entry the store reflects.", float64(r.applied))
	m.gauge("etcd_debugging_mvcc_current_revision", "Revision of this member's store.", float64(r.revision))
	m.peers(r)
}

// peerStates are the values of the label state of pgraft_peer_state, as in
// pgraft.peer_stats.
var peerStates = []struct {
	name  string
	state tracker.StateType
}{
	{"probe", tracker.StateProbe},
	{"replicate", tracker.StateReplicate},
	{"snapshot", tracker.StateSnapshot},
}

// peers writes what pgraft.peer_stats has, which only a leader knows.
func (m *metricsText) peers(r raftMetrics) {
	if len(r.peers) == 0 {
		return
	}
	each := func(name, help string, value func(p peerStat) float64) {
		m.family(name, "gauge", help)
		for _, p := range r.peers {
			m.sample(value(p), "peer", strconv.FormatUint(p.id, 10))
		}
	}
	each("pgraft_peer_match_index", "Last raft entry known to be on the member.",
		func(p peerStat) float64 { return float64(p.match) })
	each("pgraft_peer_next_index", "Next raft entry the leader will send to the member.",
		func(p peerStat) float64 { return float64(p.next) })
	each("pgraft_peer_lag_entries", "Entries in the leader's log that the member does not have yet.",
		func(p peerStat) float64 { return float64(r.lastIndex - min(p.match, r.lastIndex)) })
	each("pgraft_peer_active", "Whether a message from the member arrived within the last election timeout.",
		func(p peerStat) float64 { return oneIf(p.active) })
	each("pgraft_peer_is_learner", "Whether the member is a learner.",
		func(p peerStat) float64 { return oneIf(p.learner) })

	m.family("pgraft_peer_last_contact_seconds", "gauge",
		"Time since a raft message last arrived from the member; absent if none has.")
	for _, p := range r.peers {
		if p.lastContactMs >= 0 {
			m.sample(float64(p.lastContactMs)/1e3, "peer", strconv.FormatUint(p.id, 10))
		}
	}
	m.family("pgraft_peer_state", "gauge", "1 for the state replication to the member is in, 0 for the others.")
	for _, p := range r.peers {
		for _, s := range peerStates {
			m.sample(oneIf(p.state == s.state), "peer", strconv.FormatUint(p.id, 10), "state", s.name)
		}
	}
}

// raftCounters writes the counters behind pgraft.stats.  They are those of the
// Go layer, which pgraft.stats_reset() does not touch.
func (m *metricsText) raftCounters() {
	count := func(name, help string, value *atomic.Uint64) { m.counter(name, help, float64(value.Load())) }
	count("etcd_server_leader_changes_seen_total", "Times this member learned of a new leader.", &statLeaderChanges)
	count("pgraft_raft_elections_total", "Elections this member started.", &statElections)
	count("pgraft_raft_proposals_total", "Entries and membership changes this member handed to raft.", &statProposals)
	count("pgraft_raft_proposals_failed_total", "Proposals that raft did not accept.", &statProposalsFailed)
	count("pgraft_raft_entries_committed_total", "Raft entries this member learned were committed.", &statEntriesCommitted)
	count("pgraft_raft_commits_timed_total", "Entries whose commit this member timed as the leader.", &statCommitsTimed)
	m.counter("pgraft_raft_commit_seconds_total", "Total time those entries took to be committed.",
		float64(statCommitTimeUs.Load())/1e6)
	count("pgraft_raft_snapshots_sent_total", "Snapshots this member sent.", &statSnapshotsSent)
	count("pgraft_raft_snapshots_received_total", "Snapshots this member installed.", &statSnapshotsReceived)
	count("pgraft_raft_peer_send_failures_total", "Raft messages that could not be sent to a peer.", &statPeerSendFailures)
}

// store writes the worker's last report, if there has been one.
func (m *metricsText) store(r *storeReport, now time.Time) {
	if r == nil {
		return
	}
	m.gauge("pgraft_worker_report_age_seconds", "Time since the background worker last reported the figures of the store.",
		max(now.Sub(r.at).Seconds(), 0))
	m.counter("pgraft_entries_applied_total", "Committed entries applied to the store.", float64(r.entriesApplied))
	m.counter("pgraft_apply_seconds_total", "Total time those entries waited between commit and apply.", float64(r.applyTimeUs)/1e6)
	m.gauge("pgraft_store_size_bytes", "Size of the keys, values and leases, which the quota bounds.", float64(r.sizeBytes))
	m.gauge("etcd_server_quota_backend_bytes", "Size at which the store refuses writes that would make it grow.", float64(r.quotaBytes))
	m.gauge("pgraft_store_keys", "Keys in the store.", float64(r.keys))
	m.gauge("pgraft_store_leases", "Leases in the store.", float64(r.leases))
	m.gauge("pgraft_history_events", "Changes kept in the history that watches read.", float64(r.historyEvents))
	m.gauge("pgraft_history_size_bytes", "Size of the history.", float64(r.historyBytes))
	m.gauge("pgraft_history_oldest_revision", "Oldest revision after which the history has every change.", float64(r.oldestRevision))
}

func (m *metricsText) clientPort(s *clientServer) {
	m.gauge("pgraft_client_caught_up", "Whether this member has caught up since its start and serves the store.",
		oneIf(s.caughtUp.Load()))
	m.gauge("pgraft_client_connections", "Open connections of clients.", float64(s.conns.Load()))
	m.gauge("pgraft_client_connections_limit", "Most connections allowed at a time.", float64(s.cfg.maxConnections))
	m.counter("pgraft_client_connections_refused_total", "Connections closed because of the limit.",
		float64(s.requests.refused.Load()))
	m.gauge("pgraft_client_streams", "Open streams: watches and keepalives of leases.", float64(s.requests.streams.Load()))
	m.requests(&s.requests)
}

func (m *metricsText) requests(r *requestMetrics) {
	r.mu.Lock()
	defer r.mu.Unlock()

	keys := make([]requestKey, 0, len(r.answered))
	for k := range r.answered {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b requestKey) int {
		if c := strings.Compare(a.endpoint, b.endpoint); c != 0 {
			return c
		}
		return a.status - b.status
	})
	m.family("pgraft_client_requests_total", "counter", "Requests of clients that have ended, by HTTP status.")
	for _, k := range keys {
		m.sample(float64(r.answered[k]), "endpoint", k.endpoint, "code", strconv.Itoa(k.status))
	}

	m.family("pgraft_client_request_duration_seconds", "summary", "Time requests took, streams left out.")
	for i, k := range keys {
		t, ok := r.took[k.endpoint]
		if !ok || (i > 0 && keys[i-1].endpoint == k.endpoint) {
			continue
		}
		m.suffixed("_sum", t.total.Seconds(), "endpoint", k.endpoint)
		m.suffixed("_count", float64(t.n), "endpoint", k.endpoint)
	}
}
