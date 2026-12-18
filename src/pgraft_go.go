/*
 * pgraft_go.go
 * Go wrapper for etcd-io/raft integration with PostgreSQL
 *
 * This file provides C-callable functions that interface with the
 * etcd-io/raft library, allowing PostgreSQL to use distributed consensus.
 *
 * Based on the etcd-io/raft library patterns and best practices.
 * See: https://github.com/etcd-io/raft
 */

package main

/*
#cgo CFLAGS: -I../include
// On macOS the c-shared linker rejects undefined symbols by default; allow the
// callback below to be resolved at load time from the globally-loaded pgraft
// extension. On ELF platforms shared objects permit undefined symbols already.
#cgo darwin LDFLAGS: -Wl,-undefined,dynamic_lookup
#include <stdlib.h>
#include <stdint.h>
#include <string.h>

// Callback into the pgraft C extension to enqueue a committed Raft entry for
// application by the background worker. Defined in pgraft_go_callbacks.c and
// resolved from the globally-loaded pgraft extension at dlopen time.
extern int pgraft_enqueue_for_apply_from_go(unsigned long long raft_index, const char *data, unsigned long data_len);

// Largest entry payload the C apply queue accepts; larger proposals are refused.
extern unsigned long pgraft_apply_max_payload_from_go(void);

// Read back the highest Raft index the C layer has already applied locally, so
// raft can be configured with Applied and skip redelivering that history.
extern unsigned long long pgraft_applied_index_from_go(void);

typedef struct pgraft_go_cluster_member {
	char   *name;
	char   *peer_host;
	int		peer_port;
} pgraft_go_cluster_member;

typedef struct pgraft_go_config {
	int		node_id;
	char   *cluster_id;
	char   *address;
	int		port;
	char   *data_dir;
	pgraft_go_cluster_member *cluster_members;
	int		cluster_member_count;
	int		initial_cluster_state;
	char   *name;
	char   *listen_peer_host;
	int		listen_peer_port;
	char   *listen_client_host;
	int		listen_client_port;
	char   *advertise_client_host;
	int		advertise_client_port;
	char   *initial_advertise_peer_host;
	int		initial_advertise_peer_port;
	int		election_timeout;
	int		heartbeat_interval;
	int		snapshot_interval;
	int		quota_backend_bytes;
	int		max_request_bytes;
	int		max_snapshots;
	int		max_wals;
	int		auto_compaction_retention;
	int		auto_compaction_mode;
	int		compaction_batch_limit;
	char   *log_level;
	char   *log_outputs;
	char   *log_package_levels;
	int		client_cert_auth;
	char   *trusted_ca_file;
	char   *cert_file;
	char   *key_file;
	char   *client_cert_file;
	char   *client_key_file;
	char   *peer_trusted_ca_file;
	char   *peer_cert_file;
	char   *peer_key_file;
	int		peer_client_cert_auth;
	char   *peer_cert_allowed_cn;
	int		peer_cert_allowed_hostname;
	char   *cipher_suites;
	char   *cors;
	char   *host_whitelist;
	char   *listen_metrics_urls;
	char   *metrics;
	int		experimental_initial_corrupt_check;
	char   *experimental_corrupt_check_time;
	char   *experimental_enable_v2v3;
	int		experimental_enable_lease_checkpoint;
	int		experimental_compaction_batch_limit;
	int		experimental_peer_skip_client_san_verification;
	int		experimental_self_signed_cert_validity;
	char   *experimental_watch_progress_notify_interval;
	int		max_log_entries;
	int		batch_size;
	int		max_batch_delay;
} pgraft_go_config;
*/
import "C"

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

// ClusterMember represents a member in the initial cluster configuration
type ClusterMember struct {
	Name    string
	PeerURL string
}

// parseInitialCluster parses the initial-cluster configuration string
// Format: "member1=http://peer1:2380,member2=http://peer2:2380"
// Returns a map of member names to peer URLs
func parseInitialCluster(initialCluster string) (map[string]string, error) {
	if initialCluster == "" {
		return nil, fmt.Errorf("initial_cluster is empty")
	}

	members := make(map[string]string)

	// Split by comma to get individual members
	memberStrs := strings.Split(initialCluster, ",")

	for _, memberStr := range memberStrs {
		memberStr = strings.TrimSpace(memberStr)
		if memberStr == "" {
			continue
		}

		// Split by '=' to separate name and URL
		parts := strings.SplitN(memberStr, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid member format: %s (expected name=url)", memberStr)
		}

		name := strings.TrimSpace(parts[0])
		peerURL := strings.TrimSpace(parts[1])

		if name == "" || peerURL == "" {
			return nil, fmt.Errorf("empty name or URL in member: %s", memberStr)
		}

		// Validate URL format
		if !strings.HasPrefix(peerURL, "http://") && !strings.HasPrefix(peerURL, "https://") {
			return nil, fmt.Errorf("invalid peer URL format: %s (must start with http:// or https://)", peerURL)
		}

		members[name] = peerURL
		logInfo("parsed cluster member: %s -> %s", name, peerURL)
	}

	logInfo("parsed initial_cluster with %d members", len(members))
	return members, nil
}

// ManagedConnection wraps a net.Conn with a mutex for safe concurrent access.
// It also tracks the last activity time for connection management.
type ManagedConnection struct {
	Conn         net.Conn
	Mutex        sync.Mutex // Protects writes to the connection
	LastActivity time.Time
}

// ClusterState represents the current state of the cluster
type ClusterState struct {
	LeaderID    uint64            `json:"leader_id"`
	CurrentTerm uint64            `json:"current_term"`
	State       string            `json:"state"`
	Nodes       map[uint64]string `json:"nodes"`
	LastIndex   uint64            `json:"last_index"`
	CommitIndex uint64            `json:"commit_index"`
}

// PersistentStorage wraps MemoryStorage with disk persistence
type PersistentStorage struct {
	*raft.MemoryStorage
	dataDir string
	nodeID  uint64
	mu      sync.RWMutex
}

// StorageState represents the persistent state
type StorageState struct {
	HardState raftpb.HardState `json:"hard_state"`
	Entries   []raftpb.Entry   `json:"entries"`
	Snapshot  *raftpb.Snapshot `json:"snapshot,omitempty"`
}

// maxRaftMessageBytes caps the size of a single length-prefixed frame read
// from a peer.  The length prefix is attacker-controlled - the listener has no
// authentication, so anything that can reach the peer port can send one - and
// an unbounded make([]byte, msgLen) on a uint32 lets a single frame request up
// to 4 GiB.  This is comfortably above MaxSizePerMsg (1 MiB) plus protobuf
// overhead.
const maxRaftMessageBytes = 64 << 20 // 64 MiB

// tickInterval is how often tickLoop calls Tick().  The election timeout and
// heartbeat interval are converted to ticks with it.
const tickInterval = 100 * time.Millisecond

// Deadlines for peer I/O.  A write with no deadline blocks the single Ready
// consumer indefinitely when a peer is partitioned but its socket never
// errors, which stalls the whole node.
const (
	peerWriteTimeout = 5 * time.Second
	peerReadTimeout  = 2 * time.Second
)

// Global state following etcd-io/raft patterns
var (
	raftNode    raft.Node
	raftStorage *PersistentStorage
	raftConfig  *raft.Config
	raftCtx     context.Context
	raftCancel  context.CancelFunc
	raftTicker  *time.Ticker
	raftDone    chan struct{}

	// Communication channels
	messageChan     chan raftpb.Message // Channel for incoming Raft messages
	stopChan        chan struct{}
	recordErrorChan chan error
	reconnectChan   chan uint64 // New channel for reconnection requests

	// Cluster state and synchronization
	initialized int32
	running     int32
	raftMutex   sync.RWMutex
	nodesMutex  sync.RWMutex
	connections map[uint64]*ManagedConnection
)

// Peer activity.  peerLastHeard records when a raft message last arrived from
// each peer, and peerActivityWindow is the election timeout in wall-clock
// time: a peer that has been silent for longer than that is not active.
//
// This is deliberately not raft's Progress.RecentActive.  With CheckQuorum
// raft clears that flag for every follower at each quorum check and sets it
// again only when the follower's next message arrives, so a reader that looks
// just after a check sees a healthy follower as inactive.
var (
	peerLastHeard      = make(map[uint64]time.Time)
	peerLastHeardMutex sync.RWMutex
	peerActivityWindow time.Duration
)

// notePeerHeard records that a raft message from the peer has just arrived.
func notePeerHeard(id uint64) {
	now := time.Now()
	peerLastHeardMutex.Lock()
	peerLastHeard[id] = now
	peerLastHeardMutex.Unlock()
}

// peerHeardRecently says whether a raft message arrived from the peer within
// the last election timeout.
func peerHeardRecently(id uint64, now time.Time) bool {
	peerLastHeardMutex.RLock()
	last, ok := peerLastHeard[id]
	peerLastHeardMutex.RUnlock()
	return ok && now.Sub(last) <= peerActivityWindow
}

// Debug logging control
var debugEnabled bool = false

func logMessage(level string, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("%s:  %s", level, msg)
}

func logInfo(format string, args ...interface{}) {
	logMessage("INFO", format, args...)
}

func logError(format string, args ...interface{}) {
	logMessage("ERROR", format, args...)
}

func logWarning(format string, args ...interface{}) {
	logMessage("WARNING", format, args...)
}

// NewPersistentStorage creates a new persistent storage
func NewPersistentStorage(nodeID uint64, dataDir string) (*PersistentStorage, error) {
	ps := &PersistentStorage{
		MemoryStorage: raft.NewMemoryStorage(),
		dataDir:       dataDir,
		nodeID:        nodeID,
	}

	// Create data directory if it doesn't exist
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %v", err)
	}

	// Load existing state from disk.  Only a missing state file means a
	// fresh start; loadFromDisk returns nil in that case.  A file that exists
	// but cannot be read or parsed holds the term and vote this node has
	// already given out, and starting without them would let it vote twice
	// in the same term, so it has to stop startup instead.
	if err := ps.loadFromDisk(); err != nil {
		return nil, fmt.Errorf("cannot load raft state from %s: %v", ps.getStatePath(), err)
	}

	return ps, nil
}

// getStatePath returns the path to the state file
func (ps *PersistentStorage) getStatePath() string {
	return filepath.Join(ps.dataDir, fmt.Sprintf("node_%d_state.json", ps.nodeID))
}

// loadFromDisk loads the persistent state from disk
func (ps *PersistentStorage) loadFromDisk() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	statePath := ps.getStatePath()
	if _, err := os.Stat(statePath); err != nil {
		if os.IsNotExist(err) {
			logInfo("no existing state file found for node %d", ps.nodeID)
			return nil // No state file exists, start fresh
		}
		return fmt.Errorf("failed to stat state file: %v", err)
	}

	data, err := ioutil.ReadFile(statePath)
	if err != nil {
		return fmt.Errorf("failed to read state file: %v", err)
	}

	var state StorageState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("failed to unmarshal state: %v", err)
	}

	// Restore the snapshot FIRST: it establishes the log's lower bound, and the
	// HardState validation below needs to know about it. (Doing this after
	// SetHardState also risks ApplySnapshot resetting state we just restored.)
	snapshotIndex := uint64(0)
	if state.Snapshot != nil && !raft.IsEmptySnap(*state.Snapshot) {
		if err := ps.MemoryStorage.ApplySnapshot(*state.Snapshot); err != nil {
			return fmt.Errorf("failed to apply snapshot: %v", err)
		}
		snapshotIndex = state.Snapshot.Metadata.Index
		logInfo("restored snapshot for node %d: index=%d, term=%d",
			ps.nodeID, snapshotIndex, state.Snapshot.Metadata.Term)
	}

	// Restore log entries before HardState, so the commit validation can see
	// the real upper bound of the log.
	if len(state.Entries) > 0 {
		if err := ps.MemoryStorage.Append(state.Entries); err != nil {
			return fmt.Errorf("failed to append entries: %v", err)
		}
		logInfo("Restored %d log entries for node %d", len(state.Entries), ps.nodeID)
	}

	// Restore HardState, clamping Commit only to a genuinely higher bound.
	//
	// Commit must never be lowered below what is already durable: a snapshot at
	// index N means everything through N is committed even with no entries in
	// the log, so the old "no entries, so reset Commit to 0" rule un-committed
	// committed data. Only clamp downward when Commit really does exceed
	// everything we hold.
	if !raft.IsEmptyHardState(state.HardState) {
		validatedHardState := state.HardState

		maxIndex := snapshotIndex
		if len(state.Entries) > 0 {
			if last := state.Entries[len(state.Entries)-1].Index; last > maxIndex {
				maxIndex = last
			}
		}

		if validatedHardState.Commit > maxIndex {
			logWarning("HardState.Commit (%d) exceeds highest known index (%d), clamping",
				validatedHardState.Commit, maxIndex)
			validatedHardState.Commit = maxIndex
		}

		if err := ps.MemoryStorage.SetHardState(validatedHardState); err != nil {
			return fmt.Errorf("failed to set hard state: %v", err)
		}
		logInfo("restored hardstate for node %d: term=%d, vote=%d, commit=%d",
			ps.nodeID, validatedHardState.Term, validatedHardState.Vote, validatedHardState.Commit)
	}

	return nil
}

// Global persistence failure tracking. lastPersistenceError/Time are plain
// (non-atomic) values read and written from several goroutines, so they need
// their own mutex; the counter is atomic.
var (
	persistenceFailureCount int64
	persistenceMutex        sync.Mutex
	lastPersistenceError    string
	lastPersistenceTime     time.Time
)

func recordPersistenceFailure(err error) {
	count := atomic.AddInt64(&persistenceFailureCount, 1)

	persistenceMutex.Lock()
	lastPersistenceError = err.Error()
	persistenceMutex.Unlock()

	logError("persistence failure #%d: %v", count, err)
}

// writeFileSync writes data to path and fsyncs it before returning, so that a
// subsequent rename really does publish durable bytes.
func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}

	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}

	// The whole point of this function: without Sync the bytes may sit in the
	// page cache, and a crash can lose HardState (term/vote) or log entries
	// that raft has already been told are durable.
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}

	return f.Close()
}

// syncDir fsyncs a directory so that a rename within it is itself durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// saveToDisk saves the current state to disk.
//
// Takes the write lock, not a read lock: this function is the sole writer of
// the state file, and two concurrent callers would race on the single
// "<state>.tmp" path and publish an interleaved, corrupt file.
func (ps *PersistentStorage) saveToDisk() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	// Get current state from memory storage
	hardState, _, err := ps.MemoryStorage.InitialState()
	if err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to get initial state: %v", err)
	}

	firstIndex, err := ps.MemoryStorage.FirstIndex()
	if err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to get first index: %v", err)
	}

	lastIndex, err := ps.MemoryStorage.LastIndex()
	if err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to get last index: %v", err)
	}

	var entries []raftpb.Entry
	if lastIndex >= firstIndex {
		// maxSize MUST be unbounded here.
		//
		// Entries() runs its result through limitSize(), which stops as soon as
		// the accumulated size exceeds maxSize but always keeps at least the
		// first entry. Passing 0 therefore returned exactly ONE entry, so every
		// copy of the log written to disk held only entry firstIndex - the rest
		// was silently dropped on every save, and a restart recovered a
		// one-entry log with a commit index far past it.
		entries, err = ps.MemoryStorage.Entries(firstIndex, lastIndex+1, math.MaxUint64)
		if err != nil {
			recordPersistenceFailure(err)
			return fmt.Errorf("failed to get entries: %v", err)
		}

		if want := int(lastIndex - firstIndex + 1); len(entries) != want {
			logWarning("persisting %d of %d log entries (%d..%d)",
				len(entries), want, firstIndex, lastIndex)
		}
	}

	// Get snapshot if available
	snapshot, err := ps.MemoryStorage.Snapshot()
	var snapshotPtr *raftpb.Snapshot
	if err == nil && !raft.IsEmptySnap(snapshot) {
		snapshotPtr = &snapshot
	}

	// CRITICAL FIX: Validate that commit index doesn't exceed available entries
	// If HardState.Commit > lastIndex, clamp it to lastIndex to prevent corruption
	validatedHardState := hardState
	if validatedHardState.Commit > lastIndex {
		logWarning("WARNING: HardState.Commit (%d) exceeds lastIndex (%d), clamping to %d to prevent corruption",
			validatedHardState.Commit, lastIndex, lastIndex)
		validatedHardState.Commit = lastIndex
	}

	state := StorageState{
		HardState: validatedHardState,
		Entries:   entries,
		Snapshot:  snapshotPtr,
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to marshal state: %v", err)
	}

	statePath := ps.getStatePath()
	tmpPath := statePath + ".tmp"

	// Write to a temporary file, fsync it, rename, then fsync the directory.
	// Every step is required for the rename to leave durable state behind.
	if err := writeFileSync(tmpPath, data, 0644); err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to write temporary state file: %v", err)
	}

	if err := os.Rename(tmpPath, statePath); err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to rename state file: %v", err)
	}

	if err := syncDir(ps.dataDir); err != nil {
		recordPersistenceFailure(err)
		return fmt.Errorf("failed to sync data directory: %v", err)
	}

	persistenceMutex.Lock()
	lastPersistenceTime = time.Now()
	persistenceMutex.Unlock()

	if atomic.LoadInt64(&persistenceFailureCount) > 0 {
		logInfo("persistence recovered after %d failures",
			atomic.LoadInt64(&persistenceFailureCount))
		atomic.StoreInt64(&persistenceFailureCount, 0)
	}

	return nil
}

// SetHardState sets the hard state and persists it.
//
// The persistence error is returned, NOT swallowed. HardState carries the term
// and the vote; if it is not durable and we report success anyway, raft goes on
// to send messages and Advance() believing a vote is recorded that a crash will
// erase - which is exactly how one term ends up with two leaders.
func (ps *PersistentStorage) SetHardState(hs raftpb.HardState) error {
	if err := ps.MemoryStorage.SetHardState(hs); err != nil {
		return err
	}

	if err := ps.saveToDisk(); err != nil {
		return fmt.Errorf("failed to persist hard state: %w", err)
	}

	return nil
}

// Append appends entries and persists them.
//
// As with SetHardState, a persistence failure is returned rather than logged
// and ignored: acknowledging entries that are not on disk loses committed data.
func (ps *PersistentStorage) Append(entries []raftpb.Entry) error {
	if err := ps.MemoryStorage.Append(entries); err != nil {
		return err
	}

	if err := ps.saveToDisk(); err != nil {
		return fmt.Errorf("failed to persist %d entries: %w", len(entries), err)
	}

	return nil
}

// ApplySnapshot applies a snapshot and persists it.
//
// ErrSnapOutOfDate from the in-memory storage means it already holds this
// snapshot or a newer one.  That is the normal case when the write is being
// retried after a persistence failure, since the first attempt installed the
// snapshot in memory before failing to save it, so it is not an error here:
// what is in memory still has to reach the disk.
func (ps *PersistentStorage) ApplySnapshot(snapshot raftpb.Snapshot) error {
	if err := ps.MemoryStorage.ApplySnapshot(snapshot); err != nil && err != raft.ErrSnapOutOfDate {
		return err
	}

	// Persist to disk
	if err := ps.saveToDisk(); err != nil {
		return fmt.Errorf("failed to persist snapshot: %w", err)
	}

	return nil
}

// Compact compacts the log up to compactIndex and persists
func (ps *PersistentStorage) Compact(compactIndex uint64) error {
	if err := ps.MemoryStorage.Compact(compactIndex); err != nil {
		return err
	}

	// Persist to disk
	if err := ps.saveToDisk(); err != nil {
		return fmt.Errorf("failed to persist after compaction: %w", err)
	}

	return nil
}

// Close ensures all data is persisted and resources are cleaned up
func (ps *PersistentStorage) Close() error {
	return ps.saveToDisk()
}

// Additional required global variables
var (
	committedIndex      uint64
	appliedIndex        uint64
	lastIndex           uint64
	messagesProcessed   int64
	logEntriesCommitted int64
	heartbeatsSent      int64
	electionsTriggered  int64

	// Node and connection management
	nodes         map[uint64]string
	connMutex     sync.RWMutex
	currentNodeID uint64 // Current node's ID (set during init)

	// Cluster state
	clusterState ClusterState

	// Initial cluster configuration (all members from initial_cluster setting)
	// This is populated during initialization and never changes
	// Initial cluster members stored as ordered array (max 10 nodes)
	initialClusterMembers []clusterMember
	initialClusterMutex   sync.RWMutex

	// Error tracking
	errorCount int64
	lastError  time.Time
)

// clusterMember represents a single member in the cluster (name + address)
// Using struct for ordered storage (max 10 nodes)
type clusterMember struct {
	name string
	addr string
}

var (

	// Shutdown control
	shutdownRequested int32

	// Additional state variables
	currentTerm uint64
	votedFor    uint64
	commitIndex uint64
	lastApplied uint64
	raftState   string
	leaderID    uint64

	// Health and monitoring
	startupTime  time.Time
	healthStatus string
)

// Error recording function
func recordError(err error) {
	atomic.AddInt64(&errorCount, 1)
	lastError = time.Now()
	logError("%v", err)
}

// Network utility functions
func readUint32(conn net.Conn, value *uint32) error {
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return err
	}
	*value = binary.BigEndian.Uint32(buf)
	return nil
}

func writeUint32(conn net.Conn, value uint32) error {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, value)
	_, err := conn.Write(buf)
	return err
}

func getNetworkLatency() float64 {
	// Simple network latency measurement
	// In a real implementation, this would measure actual network latency
	return 1.0 // milliseconds
}

// Debug logging function that respects log level
func debugLog(format string, args ...interface{}) {
	if debugEnabled {
		logInfo(format, args...)
	}
}

// Set debug logging level
//
//export pgraft_go_set_debug
func pgraft_go_set_debug(enabled C.int) {
	debugEnabled = (enabled != 0)
}

// Set log output to a file
//
//export pgraft_go_set_log_file
func pgraft_go_set_log_file(logFilePath *C.char) C.int {
	goLogFilePath := C.GoString(logFilePath)

	logFile, err := os.OpenFile(goLogFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		logError("failed to open log file %s: %v", goLogFilePath, err)
		return -1
	}

	log.SetOutput(logFile)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds | log.Lshortfile)
	logInfo("Go logging redirected to %s", goLogFilePath)
	return 0
}

//export pgraft_go_start
func pgraft_go_start() C.int {
	raftMutex.Lock()
	defer raftMutex.Unlock()

	if atomic.LoadInt32(&running) == 1 {
		logInfo("WARNING - Already running")
		return 0
	}

	if atomic.LoadInt32(&initialized) == 0 {
		logInfo("ERROR - not initialized")
		return -1
	}

	logInfo("INFO - Starting background processing (worker-driven model)")

	// Configure Go runtime
	runtime.GOMAXPROCS(runtime.NumCPU())
	logInfo("Go runtime configured: GOMAXPROCS=%d, NumCPU=%d", runtime.GOMAXPROCS(0), runtime.NumCPU())

	// (Re)create the lifecycle channel/context and done channel so that a
	// start issued after a previous stop() does not launch goroutines against
	// an already-closed stopChan or a cancelled raftCtx (which would make them
	// exit immediately). Safe on first start too. Any prior context is
	// cancelled to release its resources.
	if raftCancel != nil {
		raftCancel()
	}
	stopChan = make(chan struct{})
	raftCtx, raftCancel = context.WithCancel(context.Background())
	raftDone = make(chan struct{})

	// Start the goroutines that run for as long as raft does: the single
	// Ready consumer, the single tick source, the receiver that steps
	// incoming messages and the connection monitor.
	go raftProcessingLoop()
	go tickLoop(raftNode, raftCtx, stopChan)
	go messageReceiver()
	go connectionMonitor()

	atomic.StoreInt32(&running, 1)
	logInfo("raft started: Ready processing and ticking every %v", tickInterval)

	return 0
}

//export pgraft_go_propose
func pgraft_go_propose(data *C.char, dataLen C.size_t) C.int {
	if atomic.LoadInt32(&running) == 0 {
		logError("cannot propose: raft not running")
		return -1
	}

	if raftNode == nil {
		logError("cannot propose: raftNode is nil")
		return -1
	}

	// Convert C string to Go bytes
	goData := C.GoBytes(unsafe.Pointer(data), C.int(dataLen))

	if err := checkProposalSize(len(goData)); err != nil {
		logError("cannot propose: %v", err)
		return -1
	}

	// Propose to Raft, without waiting indefinitely for a leader.
	ctx, cancel := context.WithTimeout(raftCtx, proposeTimeout)
	err := raftNode.Propose(ctx, goData)
	cancel()
	if err != nil {
		logError("failed to propose to raft: %v", err)
		return -1
	}

	logInfo("successfully proposed entry to raft")
	return 0
}

//export pgraft_go_stop
func pgraft_go_stop() C.int {
	raftMutex.Lock()
	defer raftMutex.Unlock()

	if atomic.LoadInt32(&running) == 0 {
		logInfo("WARNING - Already stopped")
		return 0
	}

	// Signal shutdown
	close(stopChan)

	// Stop ticker
	if raftTicker != nil {
		raftTicker.Stop()
	}

	// Cancel context
	if raftCancel != nil {
		raftCancel()
	}

	// Close all connections
	connMutex.Lock()
	for nodeID, managedConn := range connections {
		managedConn.Conn.Close()
		delete(connections, nodeID)
	}
	connMutex.Unlock()

	atomic.StoreInt32(&running, 0)
	logInfo("INFO - Stopped successfully")

	return 0
}

//export pgraft_go_get_node_id
func pgraft_go_get_node_id() C.int64_t {
	/* Return the current node's ID from the global variable */
	return C.int64_t(currentNodeID)
}

//export pgraft_go_get_nodes
func pgraft_go_get_nodes() *C.char {
	// Report the members of the configuration raft currently holds, which
	// includes members added and excludes members removed since startup.
	// Until raft has applied a configuration, fall back to initial_cluster.
	initialClusterMutex.RLock()
	initial := append([]clusterMember(nil), initialClusterMembers...)
	initialClusterMutex.RUnlock()

	ids := sortedMembers(getConfState())
	if len(ids) == 0 {
		for i := range initial {
			ids = append(ids, uint64(i+1))
		}
	}
	if len(ids) == 0 {
		return C.CString("[]")
	}

	// Work out which nodes are active.  A node missing from activeNodes is one
	// this node has no way of observing, and is reported as unknown (null).
	var activeNodes map[uint64]bool
	var isLeader bool
	if node, ok := liveNode(); ok {
		status := node.Status()
		activeNodes = make(map[uint64]bool)
		isLeader = (status.RaftState == raft.StateLeader)

		now := time.Now()
		if isLeader {
			// Every follower answers the leader's heartbeats, so a follower
			// is active if a message has arrived from it within the last
			// election timeout.  The leader itself is always active.
			for id := range status.Progress {
				activeNodes[id] = id == status.ID || peerHeardRecently(id, now)
			}
		} else {
			// A node that is not the leader exchanges messages only with
			// the leader, apart from votes during an election.  It can
			// therefore vouch for itself, for any peer it happens to have
			// heard from within the last election timeout, and against a
			// leader that has gone silent.  It knows nothing about the
			// other members, with or without a leader, and must not guess.
			activeNodes[status.ID] = true
			for _, id := range ids {
				if id == status.ID {
					continue
				}
				if peerHeardRecently(id, now) {
					activeNodes[id] = true
				} else if id == status.Lead {
					activeNodes[id] = false
				}
			}
		}
	}

	nodesList := make([]map[string]interface{}, 0, len(ids))
	nodesMutex.RLock()
	for _, id := range ids {
		// Members from initial_cluster have the name given there; members
		// added later are known by ID and address only.
		name := ""
		if id >= 1 && id <= uint64(len(initial)) {
			name = initial[id-1].name
		}

		// nil is marshalled as JSON null.  The leader hears from every
		// member, so a member it has no record of is simply not active.
		var isActive interface{}
		if active, known := activeNodes[id]; known {
			isActive = active
		} else if isLeader {
			isActive = false
		}

		nodesList = append(nodesList, map[string]interface{}{
			"id":      id,
			"name":    name,
			"address": nodes[id],
			"active":  isActive,
		})
	}
	nodesMutex.RUnlock()

	jsonData, err := json.Marshal(nodesList)
	if err != nil {
		logError("failed to marshal nodes: %v", err)
		return C.CString("{\"error\": \"failed to marshal nodes\"}")
	}

	return C.CString(string(jsonData))
}

//export cleanup_pgraft
func cleanup_pgraft() {
	logInfo("INFO - Cleaning up pgraft resources")

	if raftStorage != nil {
		if err := raftStorage.Close(); err != nil {
			logError("failed to close persistent storage: %v", err)
		}
	}

	if raftNode != nil {
		raftNode.Stop()
	}

	logInfo("INFO - Cleanup completed")
}

// pgraftVersion must match PGRAFT_VERSION in pgraft.c; pgraft_go_check_version()
// compares the two at load time and warns on a mismatch.
const pgraftVersion = "2.0.0"

//export pgraft_go_version
func pgraft_go_version() *C.char {
	return C.CString(pgraftVersion)
}

//export pgraft_go_test
func pgraft_go_test() C.int {
	logInfo("INFO - Test function called")
	return 0
}

// Replication state
var (
	replicationState struct {
		lastAppliedIndex  uint64
		lastSnapshotIndex uint64
		replicationLag    time.Duration
		replicationMutex  sync.RWMutex
	}
)

//export pgraft_go_init_config
func pgraft_go_init_config(config *C.struct_pgraft_go_config) (rc C.int) {
	// A panic must not cross into C, and it must not be reported as
	// success either: the caller would carry on with no raft node.
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_init_config: %v", r)
			rc = -1
		}
	}()

	// Extract configuration from C struct
	nodeID := int(config.node_id)
	address := C.GoString(config.address)
	port := int(config.port)
	clusterID := C.GoString(config.cluster_id)
	listenHost := C.GoString(config.listen_peer_host)
	dataDir := C.GoString(config.data_dir)
	nodeName := C.GoString(config.name)
	electionTimeout := int(config.election_timeout)
	heartbeatInterval := int(config.heartbeat_interval)
	snapshotInterval := int(config.snapshot_interval)
	memberCount := int(config.cluster_member_count)

	// Extract pre-parsed cluster members from C struct (already split into host/port)
	if memberCount == 0 || config.cluster_members == nil {
		logError("no cluster members provided in configuration")
		return -1
	}

	// Convert C array of cluster members to Go slice (ORDERED, no map!)
	// Using a struct slice instead of map to preserve order deterministically
	const maxClusterSize = 10

	if memberCount > maxClusterSize {
		logError("cluster size %d exceeds maximum allowed size of %d", memberCount, maxClusterSize)
		return -1
	}

	// Use package-level clusterMember type for ordered storage
	clusterMembers := make([]clusterMember, 0, maxClusterSize)
	membersSlice := (*[1 << 30]C.struct_pgraft_go_cluster_member)(unsafe.Pointer(config.cluster_members))[:memberCount:memberCount]

	logInfo("==== PARSING CLUSTER MEMBERS: memberCount=%d (max: %d) ====", memberCount, maxClusterSize)
	for i := 0; i < memberCount; i++ {
		memberName := C.GoString(membersSlice[i].name)
		peerHost := C.GoString(membersSlice[i].peer_host)
		peerPort := int(membersSlice[i].peer_port)
		peerAddr := fmt.Sprintf("%s:%d", peerHost, peerPort)

		clusterMembers = append(clusterMembers, clusterMember{name: memberName, addr: peerAddr})
		logInfo("cluster member %d: %s -> %s (host=%s, port=%d)", i+1, memberName, peerAddr, peerHost, peerPort)
	}

	// Determine node ID from position in initial_cluster (CRITICAL for consistency!)
	// Find this node's name in the ordered members list
	if nodeID == 0 && nodeName != "" {
		for i, member := range clusterMembers {
			if member.name == nodeName {
				nodeID = i + 1 // IDs start from 1
				logInfo("DETERMINED node_id=%d from position of '%s' in initial_cluster", nodeID, nodeName)
				break
			}
		}

		if nodeID == 0 {
			logError("CRITICAL: node name '%s' not found in initial_cluster members!", nodeName)
			return -1
		}
	}

	// Note: currentNodeID will be set later to the Raft ID for consistency

	logInfo("initializing node %d (name: %s, cluster: %s) at %s:%d",
		nodeID, nodeName, clusterID, address, port)
	logInfo("using etcd-style configuration: election_timeout=%dms, heartbeat_interval=%dms, snapshot_interval=%d, data_dir=%s",
		electionTimeout, heartbeatInterval, snapshotInterval, dataDir)

	// snapshot_interval is the number of applied entries between snapshots.
	// It was previously read from the config and then never used, so the log
	// was never compacted at all.
	if snapshotInterval > 0 {
		snapshotThreshold = uint64(snapshotInterval)
	} else {
		snapshotThreshold = defaultSnapshotThreshold
		logWarning("pgraft.snapshot_count not set, using default snapshot interval of %d entries",
			snapshotThreshold)
	}

	// Peers authenticate each other with a key derived from the cluster
	// token, so there has to be one.
	if clusterID == "" {
		logError("pgraft.initial_cluster_token must be set: it authenticates the peers")
		return -1
	}
	peerAuthKey = derivePeerAuthKey(clusterID)
	peerListenHost = listenHost

	// The TLS settings are accepted but not implemented.  Say so rather than
	// let anyone believe peer traffic is encrypted.
	for _, setting := range []struct{ name, value string }{
		{"pgraft.peer_cert_file", C.GoString(config.peer_cert_file)},
		{"pgraft.peer_key_file", C.GoString(config.peer_key_file)},
		{"pgraft.peer_trusted_ca_file", C.GoString(config.peer_trusted_ca_file)},
	} {
		if setting.value != "" {
			logWarning("%s is set but TLS is not implemented: peer traffic is "+
				"authenticated with pgraft.initial_cluster_token but not encrypted", setting.name)
			break
		}
	}

	logInfo("==== LOADED %d cluster members from parsed configuration ====", len(clusterMembers))

	// Store initial cluster members globally so they're accessible from all nodes
	// Already an ordered array - just copy it
	initialClusterMutex.Lock()
	initialClusterMembers = clusterMembers // Already ordered array!
	initialClusterMutex.Unlock()
	logInfo("Stored %d initial cluster members globally (deterministic array order)", len(initialClusterMembers))

	raftMutex.Lock()
	defer raftMutex.Unlock()

	if atomic.LoadInt32(&initialized) == 1 {
		logInfo("WARNING - Node already initialized, skipping")
		return 0 // Already initialized
	}

	// IMPORTANT: Determine Raft ID FIRST before creating storage
	// This ensures persistent storage uses the correct Raft ID

	// Use configured data directory (etcd-style)
	if dataDir == "" || dataDir == "(null)" {
		// Fallback to default if not specified
		dataDir = fmt.Sprintf("/tmp/pgraft_node_%d", nodeID)
		logWarning("pgraft.data_dir not set, using default: %s", dataDir)
	}

	// NOTE: Storage creation moved after Raft ID determination

	// Calculate ticks from millisecond values (etcd-style); tickLoop ticks
	// once every tickInterval.
	tickIntervalMs := int(tickInterval / time.Millisecond)
	electionTick := electionTimeout / tickIntervalMs
	heartbeatTick := heartbeatInterval / tickIntervalMs

	// Ensure minimum values
	if electionTick < 1 {
		electionTick = 10
		logInfo("WARNING - election_timeout too small, using minimum 10 ticks (1000ms)")
	}
	if heartbeatTick < 1 {
		heartbeatTick = 1
		logInfo("WARNING - heartbeat_interval too small, using minimum 1 tick (100ms)")
	}

	// raft panics on a configuration it does not accept.  Check what we can
	// up front so the operator gets an error that names the setting.
	if electionTick <= heartbeatTick {
		logError("pgraft.heartbeat_interval (%d ms, %d ticks) must be less than "+
			"pgraft.election_timeout (%d ms, %d ticks); raft cannot start",
			heartbeatInterval, heartbeatTick, electionTimeout, electionTick)
		return -1
	}

	logInfo("raft timing: electiontick=%d, heartbeatTick=%d (tick interval=%dms)",
		electionTick, heartbeatTick, tickIntervalMs)

	// NOTE: raftConfig will be fully initialized after we determine the Raft ID
	// For now, just set the timing parameters
	logInfo("raft timing prepared: electionTick=%d, heartbeatTick=%d (tick interval=%dms)",
		electionTick, heartbeatTick, tickIntervalMs)

	messageChan = make(chan raftpb.Message, 4096)
	stopChan = make(chan struct{})
	reconnectChan = make(chan uint64, 256) // Buffered channel for reconnect requests
	connections = make(map[uint64]*ManagedConnection)
	logInfo("DEBUG - Communication channels initialized")

	// Use node name from config (already extracted above)

	nodesMutex.Lock()
	if nodes == nil {
		nodes = make(map[uint64]string)
		logInfo("initialized global nodes map")
	}

	// Register all cluster members in the nodes map using sequential IDs
	// Match node name to find this node's Raft ID
	// CRITICAL: Use clusterMembers array (ordered) - array iteration is always deterministic
	var thisNodeRaftID uint64
	foundThisNode := false

	logInfo("populating nodes map from %d cluster members (using ORDERED array)", len(clusterMembers))
	for i, member := range clusterMembers {
		peerNodeID := uint64(i + 1) // IDs start from 1
		nodes[peerNodeID] = member.addr
		logInfo("added to nodes map: nodes[%d] = '%s' (member: %s)", peerNodeID, member.addr, member.name)

		if member.name == nodeName {
			thisNodeRaftID = peerNodeID
			foundThisNode = true
			logInfo("*** this node '%s' has Raft ID %d -> %s", member.name, peerNodeID, member.addr)
		} else {
			logInfo("cluster member %d: %s -> %s", peerNodeID, member.name, member.addr)
		}
	}
	logInfo("nodes map population complete - map now has %d entries", len(nodes))
	nodesMutex.Unlock()

	if !foundThisNode {
		logError("node name '%s' not found in initial_cluster configuration", nodeName)
		return -1
	}

	// IMPORTANT: Use the Raft ID as the canonical node ID
	// This ensures node_id, leader_id, and raft_id are all in the same ID space
	currentNodeID = thisNodeRaftID
	logInfo("using Raft ID %d for node '%s' (PostgreSQL node_id=%d, now using Raft ID)", thisNodeRaftID, nodeName, nodeID)

	// NOW create persistent storage using the correct Raft ID
	persistentStorage, err := NewPersistentStorage(thisNodeRaftID, dataDir)
	if err != nil {
		logError("failed to create persistent storage for Raft node %d: %v", thisNodeRaftID, err)
		return -1
	}
	raftStorage = persistentStorage
	logInfo("Persistent storage initialized at %s with Raft ID %d", dataDir, thisNodeRaftID)

	// Check if this is a restart by looking at persistent state
	hardState, confState, err := raftStorage.InitialState()
	isRestart := err == nil && (!raft.IsEmptyHardState(hardState) || len(confState.Voters) > 0)

	// Seed the tracked configuration from whatever storage recovered.
	setConfState(confState)

	// Member addresses saved by earlier configuration changes take precedence
	// over initial_cluster: they include members added since, and leave out
	// members removed since.
	saved, err := loadMembers()
	if err != nil {
		logError("cannot read the saved member addresses: %v", err)
		return -1
	}
	if saved != nil {
		nodesMutex.Lock()
		self, haveSelf := nodes[thisNodeRaftID]
		nodes = saved
		if _, ok := nodes[thisNodeRaftID]; !ok && haveSelf {
			nodes[thisNodeRaftID] = self
		}
		nodesMutex.Unlock()
		logInfo("loaded %d saved member addresses", len(saved))
	}

	// Determine where the state machine already is, so raft does not redeliver
	// entries we have already applied.
	//
	// Leaving Applied at 0 (as this used to) makes raft redeliver EVERY
	// committed entry in the log on every restart, re-running the whole
	// history against the local state machine. The applied index recorded by
	// the C layer is the authority for how far we actually got.
	startApplied := recoverAppliedIndex()

	if startApplied > hardState.Commit {
		// Never claim to have applied more than is committed: raft panics
		// if Applied is beyond its commit index.
		startApplied = hardState.Commit
	}

	// Critical exception: skipping replay is only safe once the configuration
	// can be recovered from somewhere other than the log itself.
	//
	// With no snapshot, the voter set exists ONLY as the bootstrap ConfChange
	// entries near the head of the log, and raft rebuilds it by redelivering
	// them. Setting Applied past those entries would leave this node with an
	// empty configuration, unable to vote or be counted - so in that case
	// replay from the beginning, exactly as before.
	if len(confState.Voters) == 0 && startApplied > 0 {
		logInfo("no snapshot to recover the configuration from; replaying the log "+
			"from the start instead of resuming at applied index %d", startApplied)
		startApplied = 0
	}

	// raft also panics if Applied is below the start of the log it holds:
	// the entries in between are gone from the log, so they can neither be
	// skipped nor redelivered.  That means the local state machine is
	// missing entries that this node can no longer recover by itself.
	if startApplied > 0 {
		firstIndex, err := raftStorage.FirstIndex()
		if err != nil {
			logError("cannot read the first raft log index: %v", err)
			return -1
		}
		if startApplied < firstIndex-1 {
			logError("the local state machine has applied up to index %d, but the "+
				"raft log only goes back to index %d; the entries in between are "+
				"no longer available, so this node cannot be restarted from its "+
				"own state", startApplied, firstIndex)
			return -1
		}
	}

	atomic.StoreUint64(&appliedIndex, startApplied)
	logInfo("state machine resuming at applied index %d (commit=%d)", startApplied, hardState.Commit)

	// NOW create the Raft configuration with the correct ID and storage
	raftConfig = &raft.Config{
		ID:              thisNodeRaftID,
		ElectionTick:    electionTick,
		HeartbeatTick:   heartbeatTick,
		Storage:         raftStorage,
		Applied:         startApplied,
		MaxInflightMsgs: 256,
		MaxSizePerMsg:   1024 * 1024, // 1MB
		PreVote:         true,        // Enable PreVote for better elections (etcd best practice)
		// A leader that cannot hear from a majority within an election
		// timeout steps down, so an isolated leader stops reporting itself
		// as leader instead of doing so indefinitely.
		CheckQuorum: true,
	}
	peerActivityWindow = time.Duration(electionTick*tickIntervalMs) * time.Millisecond
	logInfo("Raft configuration created with ID=%d, Applied=%d", thisNodeRaftID, startApplied)

	// With pgraft.initial_cluster_state = 'existing' this node is joining a
	// cluster that is already running.  It must not bootstrap a cluster of
	// its own: it starts with empty state and no configuration, and waits
	// for the leader, where pgraft.add_node() has been run for it, to send
	// it the log (or a snapshot) with the configuration in it.
	joining := !isRestart && config.initial_cluster_state == 0

	// A new cluster is bootstrapped with one configuration change per member
	// of initial_cluster, in ID order so every member builds the same log,
	// and each carrying the member's address like any later change does.
	var peers []raft.Peer
	if !isRestart && !joining {
		for i, member := range clusterMembers {
			peers = append(peers, raft.Peer{ID: uint64(i + 1), Context: []byte(member.addr)})
		}
	}

	node, err := startRaftNode(raftConfig, isRestart || joining, peers)
	if err != nil {
		logError("cannot start raft node %d: %v", thisNodeRaftID, err)
		return -1
	}
	raftNode = node
	switch {
	case isRestart:
		logInfo("node %d ('%s') restarted from persistent state (term=%d, commit=%d)",
			thisNodeRaftID, nodeName, hardState.Term, hardState.Commit)
	case joining:
		logInfo("node %d ('%s') is joining an existing cluster; it takes part once "+
			"pgraft.add_node(%d, ...) has been run on the leader",
			thisNodeRaftID, nodeName, thisNodeRaftID)
	default:
		logInfo("node %d ('%s') bootstrapped a new cluster with %d members from initial_cluster",
			thisNodeRaftID, nodeName, len(peers))
	}

	// Verify raftNode was created successfully
	if raftNode == nil {
		logError("Failed to create Raft node for node %d", nodeID)
		return -1
	}

	// Initialize context before using it
	raftCtx, raftCancel = context.WithCancel(context.Background())
	logInfo("DEBUG - Context initialized")

	logInfo("Bootstrap node %d created with %d initial peers", nodeID, len(peers))

	// appliedIndex was set above from recovered state; do not zero it here.
	atomic.StoreUint64(&committedIndex, hardState.Commit)

	logInfo("INFO - Raft node initialized, goroutines will be started separately via pgraft_go_start()")

	atomic.StoreInt32(&initialized, 1)
	logInfo("Node %d initialized successfully with etcd-style configuration (cluster: %s)", nodeID, clusterID)

	return 0
}

// startRaftNode starts or restarts the raft node.  raft reports a
// configuration it cannot use by panicking; turn that into an error so that
// initialization fails instead of carrying on without a node.
func startRaftNode(cfg *raft.Config, restart bool, peers []raft.Peer) (node raft.Node, err error) {
	defer func() {
		if r := recover(); r != nil {
			node = nil
			err = fmt.Errorf("raft rejected the configuration: %v", r)
		}
	}()

	if restart {
		return raft.RestartNode(cfg), nil
	}
	return raft.StartNode(cfg, peers), nil
}

// Helper function to establish initial connections to all peers
// This should be called AFTER pgraft_go_start() from the background worker
//
// Only the peers this node is responsible for dialing (those with a higher
// ID) are dialed; the others dial this node.  The connection monitor keeps
// retrying any that cannot be reached yet.
//
//export pgraft_go_connect_to_peers
func pgraft_go_connect_to_peers() C.int {
	for id, addr := range peersToDial() {
		go func(id uint64, addr string) {
			if err := connectToPeer(id, addr); err != nil {
				debugLog("cannot connect to node %d at %s yet: %v", id, addr, err)
			}
		}(id, addr)
	}
	return 0
}

//export pgraft_go_init
func pgraft_go_init(nodeID C.int, address *C.char, port C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_init: %v", r)
			rc = -1
		}
	}()

	logInfo("Legacy pgraft_go_init called for node %d at %s:%d", nodeID, C.GoString(address), int(port))
	logInfo("WARNING - Using legacy init function. Consider migrating to pgraft_go_init_config for etcd-style configuration")

	raftMutex.Lock()
	defer raftMutex.Unlock()

	if atomic.LoadInt32(&initialized) == 1 {
		logInfo("WARNING - Node already initialized, skipping")
		return 0 // Already initialized
	}

	// Create data directory for persistent storage
	dataDir := fmt.Sprintf("/tmp/pgraft_node_%d", nodeID)

	persistentStorage, err := NewPersistentStorage(uint64(nodeID), dataDir)
	if err != nil {
		logError("failed to create persistent storage for node %d: %v", nodeID, err)
		return -1
	}
	raftStorage = persistentStorage
	logInfo("Persistent storage initialized at %s", dataDir)

	raftConfig = &raft.Config{
		ID:              uint64(nodeID),
		ElectionTick:    10, // 10 ticks * 100ms = 1 second election timeout
		HeartbeatTick:   1,  // 1 tick * 100ms = 100ms heartbeat interval
		Storage:         raftStorage,
		MaxInflightMsgs: 256,
		MaxSizePerMsg:   1024 * 1024, // 1MB
		PreVote:         true,        // Enable PreVote for better elections
		CheckQuorum:     true,        // See the comment on the main config above
	}
	peerActivityWindow = time.Second // ElectionTick above, at 100ms a tick
	logInfo("DEBUG - Raft configuration created")
	logInfo("Go library version: %s", C.GoString(pgraft_go_version()))

	messageChan = make(chan raftpb.Message, 4096)
	stopChan = make(chan struct{})
	reconnectChan = make(chan uint64, 256) // Buffered channel for reconnect requests
	connections = make(map[uint64]*ManagedConnection)
	// connMutex is a global RWMutex, no need to re-initialize here
	logInfo("DEBUG - Communication channels initialized")

	nodesMutex.Lock()
	if nodes == nil {
		nodes = make(map[uint64]string)
	}
	nodes[uint64(nodeID)] = fmt.Sprintf("%s:%d", C.GoString(address), int(port))
	nodesMutex.Unlock()
	logInfo("Self node registered: %d -> %s", nodeID, nodes[uint64(nodeID)])

	// Check if this is a restart by looking at persistent state
	hardState, confState, err := raftStorage.InitialState()
	isRestart := err == nil && (!raft.IsEmptyHardState(hardState) || len(confState.Voters) > 0)

	var peers []raft.Peer
	if isRestart {
		// This is a restart - use RestartNode with existing state
		logInfo("node %d restarting from persistent state (term=%d, commit=%d)",
			nodeID, hardState.Term, hardState.Commit)
	} else {
		// This is a new node - start as single-node cluster
		peers = []raft.Peer{{ID: uint64(nodeID)}}
	}
	node, err := startRaftNode(raftConfig, isRestart, peers)
	if err != nil {
		logError("cannot start raft node %d: %v", nodeID, err)
		return -1
	}
	raftNode = node

	// Verify raftNode was created successfully
	if raftNode == nil {
		logError("Failed to create Raft node for node %d", nodeID)
		return -1
	}

	// Initialize context before using it
	raftCtx, raftCancel = context.WithCancel(context.Background())
	logInfo("DEBUG - Context initialized")

	logInfo("Bootstrap node %d created with %d initial peers", nodeID, len(peers))

	// Note: ConfChange will be handled by background processing after start
	logInfo("INFO - Initial configuration will be handled by background processing")

	logInfo("INFO - Raft node initialized, goroutines will be started separately")

	// Initialize applied and committed indices
	atomic.StoreUint64(&appliedIndex, 0)
	atomic.StoreUint64(&committedIndex, 0)

	// Note: Goroutines will be started separately via pgraft_go_start to avoid
	// multithreading during PostgreSQL startup
	logInfo("INFO - Raft node initialized, goroutines will be started separately")

	// Ticker will be started separately via pgraft_go_start
	logInfo("DEBUG - Ticker initialization deferred")
	logInfo("INFO - Raft initialization complete, ready to start goroutines")

	logInfo("DEBUG - All Raft processing goroutines started successfully")

	// Initialize metrics
	atomic.StoreInt64(&messagesProcessed, 0)
	atomic.StoreInt64(&logEntriesCommitted, 0)
	atomic.StoreInt64(&heartbeatsSent, 0)
	atomic.StoreInt64(&electionsTriggered, 0)
	atomic.StoreInt64(&errorCount, 0)

	startupTime = time.Now()
	healthStatus = "initializing"

	atomic.StoreInt32(&initialized, 1)
	logInfo("Initialization completed successfully for node %d at %s:%d", nodeID, C.GoString(address), int(port))

	logInfo("INFO - Returning success from initialization")
	return 0
}

//export pgraft_go_start_background
func pgraft_go_start_background() C.int {
	// Intentionally a no-op.
	//
	// etcd/raft requires EXACTLY ONE consumer of raftNode.Ready() that
	// persists -> sends -> applies -> Advance() in order, and a single tick
	// source. That single consumer is raftProcessingLoop()/processReady()
	// and the single tick source is tickLoop(), both started by
	// pgraft_go_start.
	//
	// This function used to additionally launch processRaftReady() (a second
	// Ready consumer) and processRaftTicker() (a second ticker), which raced
	// the primary loop for Ready structs and doubled the logical clock. Those
	// goroutines are no longer started; the function is retained only so the
	// existing C call site remains valid.
	debugLog("start_background: no-op (single Ready consumer + single tick source)")
	return 0
}

//export pgraft_go_add_peer
func pgraft_go_add_peer(nodeID C.int, address *C.char, port C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_add_peer: %v", r)
			rc = -1
		}
	}()

	id := uint64(nodeID)
	nodeAddr := fmt.Sprintf("%s:%d", C.GoString(address), int(port))

	node, ok := liveNode()
	if !ok {
		logError("cannot add node %d: raft is not running", id)
		return proposeNotRunning
	}

	// Adding a node that is already a member is not an error, so that a
	// caller that retries after a timeout sees the change it asked for.
	if isMember(node.Status().Config, id) {
		logInfo("node %d is already a member", id)
		return 0
	}

	// Remember the address now so that this node can reach the new member as
	// soon as the change is applied.
	nodesMutex.Lock()
	nodes[id] = nodeAddr
	nodesMutex.Unlock()

	cc := raftpb.ConfChange{
		Type:    raftpb.ConfChangeAddNode,
		NodeID:  id,
		Context: []byte(nodeAddr),
	}
	if err := proposeConfChangeAndWait(node, cc); err != nil {
		logError("cannot add node %d at %s: %v", id, nodeAddr, err)
		return proposeErrorCode(err)
	}

	if shouldDial(id) {
		go func() {
			if err := connectToPeer(id, nodeAddr); err != nil {
				debugLog("cannot connect to new member %d at %s yet: %v", id, nodeAddr, err)
			}
		}()
	}

	logInfo("added node %d at %s", id, nodeAddr)
	return 0
}

//export pgraft_go_remove_peer
func pgraft_go_remove_peer(nodeID C.int) (rc C.int) {
	// A panic here would propagate out through cgo and take down the
	// PostgreSQL background worker process, so recover like the other
	// exported entry points do, and report it as a failure.
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_remove_peer: %v", r)
			rc = -1
		}
	}()

	id := uint64(nodeID)

	node, ok := liveNode()
	if !ok {
		logError("cannot remove node %d: raft is not running", id)
		return proposeNotRunning
	}

	// Removing a node that is not a member is not an error either.
	if !isMember(node.Status().Config, id) {
		logInfo("node %d is not a member", id)
		return 0
	}

	cc := raftpb.ConfChange{
		Type:   raftpb.ConfChangeRemoveNode,
		NodeID: id,
	}
	// The transport is left alone here.  The node being removed may well be
	// needed for the quorum that commits its own removal, so its connection
	// and address are dropped from the apply path once the change has been
	// applied, on every node alike.
	if err := proposeConfChangeAndWait(node, cc); err != nil {
		logError("cannot remove node %d: %v", id, err)
		return proposeErrorCode(err)
	}

	logInfo("removed node %d", id)
	return 0
}

//export pgraft_go_get_state
func pgraft_go_get_state() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		return C.CString("stopped")
	}

	status := raftNode.Status()

	switch status.RaftState {
	case raft.StateFollower:
		return C.CString("follower")
	case raft.StateCandidate:
		return C.CString("candidate")
	case raft.StateLeader:
		return C.CString("leader")
	default:
		return C.CString("unknown")
	}
}

//export pgraft_go_get_leader
func pgraft_go_get_leader() (rc C.int64_t) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_get_leader: %v", r)
			rc = -1
		}
	}()

	logInfo("pgraft_go_get_leader called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	// Note: Don't check running flag as SQL functions run in different processes
	// The Go library is already loaded and initialized

	if raftNode == nil {
		logInfo("get_leader - raftNode is nil")
		return -1
	}

	status := raftNode.Status()
	logInfo("get_leader - status.Lead=%d, status.RaftState=%d", status.Lead, status.RaftState)

	// Return the leader ID - if this node is the leader, return its ID, otherwise return status.Lead
	if status.RaftState == raft.StateLeader {
		return C.int64_t(raftConfig.ID)
	}
	return C.int64_t(status.Lead)
}

//export pgraft_go_get_term
func pgraft_go_get_term() (rc C.int32_t) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_get_term: %v", r)
			rc = -1
		}
	}()

	logInfo("pgraft_go_get_term called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	// Note: Don't check running flag as SQL functions run in different processes
	// The Go library is already loaded and initialized

	if raftNode == nil {
		logInfo("get_term - raftNode is nil")
		return -1
	}

	status := raftNode.Status()
	logInfo("get_term - returning term: %d", status.Term)
	return C.int32_t(status.Term)
}

//export pgraft_go_is_initialized
func pgraft_go_is_initialized() C.int {
	if atomic.LoadInt32(&initialized) == 1 {
		return 1
	}
	return 0
}

//export pgraft_go_is_leader
func pgraft_go_is_leader() (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_is_leader: %v", r)
			rc = -1
		}
	}()

	logInfo("pgraft_go_is_leader called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		logInfo("is_leader - not running")
		return -1 /* Not ready */
	}

	if raftNode == nil {
		logInfo("is_leader - raftNode is nil")
		return -1 /* Not ready */
	}

	status := raftNode.Status()
	isLeader := status.Lead == status.ID
	logInfo("is_leader - status.ID=%d, status.Lead=%d, isLeader=%v", status.ID, status.Lead, isLeader)

	if isLeader {
		return 1
	}
	return 0
}

// pgraft_go_append_log proposes an entry and waits until it has been
// committed and handed to the apply queue.  It returns 0 on success and a
// negative code otherwise (see the propose* constants); the entry may still
// be committed later after a timeout, as with any raft proposal whose outcome
// is not known.
//
//export pgraft_go_append_log
func pgraft_go_append_log(data *C.char, length C.int) C.int {
	node, ok := liveNode()
	if !ok {
		return proposeNotRunning
	}

	goData := C.GoBytes(unsafe.Pointer(data), length)

	if err := checkProposalSize(len(goData)); err != nil {
		logError("cannot append log entry: %v", err)
		return proposeTooLarge
	}

	if err := proposeAndWait(node, goData); err != nil {
		logError("log entry of %d bytes was not committed: %v", len(goData), err)
		return proposeErrorCode(err)
	}

	atomic.AddInt64(&logEntriesCommitted, 1)
	return 0
}

//export pgraft_go_get_stats
func pgraft_go_get_stats() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	connMutex.RLock()
	connectedNodes := len(connections)
	connMutex.RUnlock()

	stats := map[string]interface{}{
		"initialized":           atomic.LoadInt32(&initialized) == 1,
		"running":               atomic.LoadInt32(&running) == 1,
		"messages_processed":    atomic.LoadInt64(&messagesProcessed),
		"log_entries_committed": atomic.LoadInt64(&logEntriesCommitted),
		"heartbeats_sent":       atomic.LoadInt64(&heartbeatsSent),
		"elections_triggered":   atomic.LoadInt64(&electionsTriggered),
		"error_count":           atomic.LoadInt64(&errorCount),
		"applied_index":         atomic.LoadUint64(&appliedIndex),
		"committed_index":       atomic.LoadUint64(&committedIndex),
		"uptime_seconds":        time.Since(startupTime).Seconds(),
		"health_status":         healthStatus,
		"connected_nodes":       connectedNodes,
	}

	jsonData, err := json.Marshal(stats)
	if err != nil {
		return C.CString("{\"error\": \"failed to marshal stats\"}")
	}

	return C.CString(string(jsonData))
}

//export pgraft_go_get_logs
func pgraft_go_get_logs() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		return C.CString("[]")
	}

	// Get logs from storage
	firstIndex, _ := raftStorage.FirstIndex()
	lastIndex, _ := raftStorage.LastIndex()

	logs := make([]map[string]interface{}, 0)

	for i := firstIndex; i <= lastIndex; i++ {
		entries, err := raftStorage.Entries(i, i+1, 0)
		if err != nil || len(entries) == 0 {
			continue
		}

		entry := entries[0]
		logEntry := map[string]interface{}{
			"index":     entry.Index,
			"term":      entry.Term,
			"type":      entry.Type.String(),
			"data":      string(entry.Data),
			"committed": entry.Index <= atomic.LoadUint64(&committedIndex),
		}

		logs = append(logs, logEntry)
	}

	jsonData, err := json.Marshal(logs)
	if err != nil {
		return C.CString("{\"error\": \"failed to marshal logs\"}")
	}

	return C.CString(string(jsonData))
}

//export pgraft_go_commit_log
func pgraft_go_commit_log(index C.long) C.int {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		return -1
	}

	// In etcd-io/raft, commits happen automatically
	// This function is mainly for compatibility
	atomic.StoreUint64(&committedIndex, uint64(index))

	return 0
}

//export pgraft_go_step_message
func pgraft_go_step_message(data *C.char, length C.int) C.int {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		return -1
	}

	// Convert C data to Go byte slice
	goData := C.GoBytes(unsafe.Pointer(data), length)

	// Parse as raftpb.Message
	var msg raftpb.Message
	if err := msg.Unmarshal(goData); err != nil {
		logInfo("failed to unmarshal message: %v", err)
		return -1
	}

	// Step the message
	raftNode.Step(raftCtx, msg)

	atomic.AddInt64(&messagesProcessed, 1)

	return 0
}

//export pgraft_go_get_network_status
func pgraft_go_get_network_status() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	connMutex.RLock()
	nodesConnected := len(connections)
	connMutex.RUnlock()

	networkStatus := map[string]interface{}{
		"nodes_connected":    nodesConnected,
		"messages_processed": atomic.LoadInt64(&messagesProcessed),
		"network_latency":    getNetworkLatency(),
		"connection_status":  "active",
	}

	jsonData, err := json.Marshal(networkStatus)
	if err != nil {
		return C.CString("{\"error\": \"failed to marshal network status\"}")
	}

	return C.CString(string(jsonData))
}

//export pgraft_go_free_string
func pgraft_go_free_string(str *C.char) {
	C.free(unsafe.Pointer(str))
}

// pgraft_go_tick used to drive raft's logical clock from the background
// worker's loop.  Ticks now come from tickLoop, a goroutine of their own, so
// this is a no-op kept because the C side still calls it.  It returns 0 while
// the internal ticker is running and -1 otherwise.
//
//export pgraft_go_tick
func pgraft_go_tick() C.int {
	if atomic.LoadInt32(&running) == 0 {
		return -1
	}
	return 0
}

// tickLoop drives raft's logical clock, one Tick() every tickInterval.
//
// electionTick and heartbeatTick are computed from the configured timeouts on
// the assumption that a tick happens every tickInterval.  Ticking from the
// background worker's loop broke that assumption whenever the worker was busy
// (a command, a startup delay): a leader that stops ticking stops sending
// heartbeats and loses its leadership.  A goroutine of its own keeps ticking
// whatever the worker is doing.
func tickLoop(node raft.Node, ctx context.Context, stop <-chan struct{}) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			node.Tick()

			// A single-member cluster has nobody to wait for, so campaign
			// straight away instead of after an election timeout.
			if first {
				first = false
				status := node.Status()
				if len(status.Config.Voters[0]) == 1 && status.RaftState != raft.StateLeader {
					logInfo("single-member cluster, campaigning immediately")
					node.Campaign(ctx)
				}
			}
		}
	}
}

// Separate Ready processing loop (etcd/raft recommended pattern)
func raftProcessingLoop() {
	defer func() {
		if raftDone != nil {
			close(raftDone)
		}
	}()

	logInfo("Ready processing loop started")

	// Safety check
	if raftNode == nil {
		logInfo("CRITICAL ERROR - raftNode is nil in processing loop")
		return
	}

	logInfo("Ready processing loop initialized (raftNode confirmed)")

	for {
		select {
		case <-raftCtx.Done():
			logInfo("Ready processing loop stopping (context done)")
			return
		case <-stopChan:
			logInfo("Ready processing loop stopping (stop signal)")
			return
		case rd := <-raftNode.Ready():
			logInfo("DEBUG - Received Ready message from Raft node")
			processReady(rd)
		}
	}
}

// persistReady makes the snapshot, entries and HardState of a Ready durable,
// in that order.  It can be called again for the same Ready after a failure:
// every step first updates the in-memory storage, which accepts being given
// the same data twice, and then rewrites the state file from it.
func persistReady(rd raft.Ready) error {
	// 1. Persist snapshot to storage first (before appending entries).
	if !raft.IsEmptySnap(rd.Snapshot) {
		logInfo("Applying snapshot at index %d, term %d to storage", rd.Snapshot.Metadata.Index, rd.Snapshot.Metadata.Term)
		if err := raftStorage.ApplySnapshot(rd.Snapshot); err != nil {
			return err
		}
	}

	// 2. Persist entries BEFORE HardState so HardState.Commit never references
	//    entries that are not yet on disk.
	if len(rd.Entries) > 0 {
		if err := raftStorage.Append(rd.Entries); err != nil {
			return err
		}
		logInfo("Persisted %d entries", len(rd.Entries))
	}

	// 3. Persist HardState after entries are safely on disk.
	if !raft.IsEmptyHardState(rd.HardState) {
		if err := raftStorage.SetHardState(rd.HardState); err != nil {
			return fmt.Errorf("HardState term=%d, vote=%d: %w",
				rd.HardState.Term, rd.HardState.Vote, err)
		}
		logInfo("Persisted HardState: term=%d, vote=%d, commit=%d", rd.HardState.Term, rd.HardState.Vote, rd.HardState.Commit)
	}

	return nil
}

// persistReadyUntilDurable calls persistReady until it succeeds, waiting
// between attempts.  It returns false only if the node is shut down first.
//
// Nothing is sent, applied or advanced while it waits, so a node whose disk
// has failed falls silent: a follower stops acknowledging, and a leader stops
// sending heartbeats and steps down at its next quorum check.  Once the write
// goes through the node carries on from where it was.
func persistReadyUntilDurable(rd raft.Ready) bool {
	const maxDelay = 5 * time.Second
	delay := 100 * time.Millisecond

	for {
		err := persistReady(rd)
		if err == nil {
			return true
		}
		logError("raft state is not durable, retrying in %v: %v", delay, err)

		select {
		case <-raftCtx.Done():
			return false
		case <-stopChan:
			return false
		case <-time.After(delay):
		}

		if delay *= 2; delay > maxDelay {
			delay = maxDelay
		}
	}
}

// Process Ready messages: persist, send, apply, advance
//
// A panic in here is deliberately not recovered.  It used to be, and the
// function then returned without calling Advance(), after which raft hands
// out no further Ready: the node stayed up but never again sent, persisted or
// applied anything.  A panic means raft or our storage is in a state we do
// not understand, so the process has to go down and be restarted from its
// durable state.
func processReady(rd raft.Ready) {

	// No mutex needed - only called from raftProcessingLoop goroutine

	status := raftNode.Status()
	logInfo("processing ready: messages=%d, entries=%d, committed=%d, hardstate=%v, snapshot=%v. current raft status: state=%s, term=%d, lead=%d",
		len(rd.Messages), len(rd.Entries), len(rd.CommittedEntries), !raft.IsEmptyHardState(rd.HardState), !raft.IsEmptySnap(rd.Snapshot),
		status.RaftState.String(), status.Term, status.Lead)

	if raftStorage == nil {
		logInfo("ERROR - raftStorage is nil, cannot process Ready")
		return
	}

	// etcd/raft persistence order (see etcd raftexample):
	//   1. persist snapshot to storage (it compacts/replaces the log),
	//   2. append new entries,
	//   3. persist HardState,
	//   4. send messages,
	//   5. apply snapshot + committed entries to the state machine,
	//   6. Advance().
	// The snapshot MUST be persisted and applied before Advance(), otherwise
	// raft is told the snapshot is durable while it is not, and appliedIndex
	// can be clobbered by committed entries.

	// Steps 1-3.  A persistence failure there means we must NOT continue to
	// steps 4-6: sending messages or calling Advance() would tell the cluster
	// (and raft itself) that state is durable when it is not.  Nor can we
	// simply return: the node hands out no further Ready until Advance() has
	// been called for this one, so the write has to be retried here.
	if !persistReadyUntilDurable(rd) {
		logInfo("stopping before raft state was durable, not advancing")
		return
	}
	if !raft.IsEmptyHardState(rd.HardState) {
		// Maintain committedIndex from the authoritative commit index. This
		// is done here because this is the single Ready consumer.
		atomic.StoreUint64(&committedIndex, rd.HardState.Commit)
	}

	// 4. Send outgoing messages.
	logInfo("About to send %d messages...", len(rd.Messages))
	for _, msg := range rd.Messages {
		deliverMessage(msg)
	}
	if len(rd.Messages) > 0 {
		logInfo("Sent %d messages", len(rd.Messages))
	}

	// 5a. Apply the snapshot to the state machine (advance appliedIndex).
	if !raft.IsEmptySnap(rd.Snapshot) {
		atomic.StoreUint64(&appliedIndex, rd.Snapshot.Metadata.Index)
		logInfo("Snapshot applied, appliedIndex updated to %d", rd.Snapshot.Metadata.Index)
	}

	// 5b. Apply committed entries to the state machine. applyEntry() owns the
	//     appliedIndex update (atomically) for each entry type.
	if len(rd.CommittedEntries) > 0 {
		logInfo("Applying %d committed entries. Current applied index: %d", len(rd.CommittedEntries), atomic.LoadUint64(&appliedIndex))
		for _, entry := range rd.CommittedEntries {
			if entry.Index <= atomic.LoadUint64(&appliedIndex) {
				continue // already applied
			}
			if !applyEntry(entry) {
				// Shutting down while waiting for the apply queue.  Do
				// not Advance(): raft must not believe the rest of this
				// Ready was applied.
				logInfo("stopping with committed entries not yet applied, not advancing")
				return
			}
		}
		logInfo("Applied %d committed entries", len(rd.CommittedEntries))
	}

	// 6. After all local processing, advance the Raft node.
	raftNode.Advance()

	// 7. Snapshot and compact once enough entries have accumulated.
	//
	// Nothing used to call CreateSnapshot() or Compact() on the live path, so
	// the log grew without bound - and because saveToDisk() rewrites the whole
	// log as indented JSON on every append, that made each write progressively
	// more expensive. Truncating behind the applied index keeps both the file
	// and the per-write cost bounded.
	maybeCompactLog()
	status = raftNode.Status() // Get updated status after Advance
	logInfo("post-advance raft status: state=%s, term=%d, lead=%d",
		status.RaftState.String(), status.Term, status.Lead)

	// Update clusterState.LeaderID and CurrentTerm based on the current Raft status.
	if status.RaftState == raft.StateLeader {
		clusterState.LeaderID = status.ID
	} else if status.Lead != 0 {
		clusterState.LeaderID = status.Lead
	} else {
		clusterState.LeaderID = 0 // No leader elected yet or unknown
	}
	clusterState.CurrentTerm = status.Term
	clusterState.State = status.RaftState.String()
	logInfo("Shared memory updated: LeaderID=%d, CurrentTerm=%d, State=%s", clusterState.LeaderID, clusterState.CurrentTerm, clusterState.State)

	// Update clusterState.Nodes from Status().Progress. Reads of the shared
	// 'nodes' map must be done under nodesMutex; add_peer/remove_peer and
	// updateTransportMembership write it concurrently.
	currentNodes := make(map[uint64]string)
	nodesMutex.RLock()
	for id := range status.Progress {
		if addr, ok := nodes[id]; ok {
			currentNodes[id] = addr
		} else {
			logWarning("Node %d in Raft progress but not in local nodes map", id)
		}
	}
	if _, ok := currentNodes[raftConfig.ID]; !ok {
		if addr, ok := nodes[raftConfig.ID]; ok {
			currentNodes[raftConfig.ID] = addr
		}
	}
	nodesMutex.RUnlock()
	clusterState.Nodes = currentNodes
	logInfo("clusterState.Nodes updated. Current nodes: %v", clusterState.Nodes)
}

// Message receiver routes all messages through main loop
func messageReceiver() {
	logInfo("Message receiver started (routing to main loop)")

	for {
		select {
		case <-stopChan:
			logInfo("Message receiver stopped")
			return
		case msg := <-messageChan:
			// Route the message to the main raftProcessingLoop by stepping the node.
			// This ensures all message processing goes through the Raft node's Step function.
			// No need for separate goroutine here as raftProcessingLoop handles it.
			raftMutex.RLock()
			raftNode.Step(raftCtx, msg)
			raftMutex.RUnlock()
			atomic.AddInt64(&messagesProcessed, 1)
			debugLog("Processed incoming message from %d to %d (type=%s, term=%d)", msg.From, msg.To, msg.Type.String(), msg.Term)
		}
	}
}

// Return codes of the proposing entry points (pgraft_go_append_log,
// pgraft_go_add_peer, pgraft_go_remove_peer).
const (
	proposeNotRunning = -1 // raft is not running
	proposeTooLarge   = -2 // payload exceeds what can be applied
	proposeFailed     = -3 // raft did not accept the proposal in time
	proposeTimedOut   = -4 // accepted, but not applied in time
	proposeStopped    = -5 // shut down while waiting
)

// How long a proposal may wait for raft to accept it (raft blocks proposals
// while no leader is known), and then for it to be applied.
const (
	proposeTimeout = 5 * time.Second
	applyTimeout   = 10 * time.Second
)

var (
	errApplyTimeout = errors.New("not applied within the timeout")
	errStopped      = errors.New("raft is shutting down")
)

// proposeErrorCode maps an error from proposeAndWait or
// proposeConfChangeAndWait to the code returned to C.
func proposeErrorCode(err error) C.int {
	switch {
	case errors.Is(err, errApplyTimeout):
		return proposeTimedOut
	case errors.Is(err, errStopped):
		return proposeStopped
	default:
		return proposeFailed
	}
}

// liveNode returns the raft node and whether raft is running.  raftMutex is
// held only while reading, never across a proposal or a wait: the receiver
// takes it to step every incoming message, votes included.
func liveNode() (raft.Node, bool) {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 || raftNode == nil {
		return nil, false
	}
	return raftNode, true
}

// isMember says whether id is a voter or learner in the configuration.
func isMember(cfg tracker.Config, id uint64) bool {
	if _, ok := cfg.Voters[0][id]; ok {
		return true
	}
	if _, ok := cfg.Voters[1][id]; ok {
		return true
	}
	if _, ok := cfg.Learners[id]; ok {
		return true
	}
	_, ok := cfg.LearnersNext[id]
	return ok
}

// Waiters for proposals to be applied.  A data proposal is matched by its
// payload (every payload carries a client id and a timestamp), a
// configuration change by its type and node.  Each key holds a FIFO of
// waiters so that identical payloads are matched in order.
var (
	applyWaitMu     sync.Mutex
	dataWaiters     = make(map[string][]chan struct{})
	confWaiters     = make(map[string][]chan struct{})
	applyWaiterRefs int32 // number of registered waiters, read without the lock
)

func confWaitKey(t raftpb.ConfChangeType, id uint64) string {
	return fmt.Sprintf("%d/%d", int32(t), id)
}

func addWaiter(m map[string][]chan struct{}, key string) chan struct{} {
	ch := make(chan struct{})
	applyWaitMu.Lock()
	m[key] = append(m[key], ch)
	atomic.AddInt32(&applyWaiterRefs, 1)
	applyWaitMu.Unlock()
	return ch
}

// dropWaiter removes ch, returning false if it was already notified.
func dropWaiter(m map[string][]chan struct{}, key string, ch chan struct{}) bool {
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	list := m[key]
	for i, c := range list {
		if c == ch {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(m, key)
			} else {
				m[key] = list
			}
			atomic.AddInt32(&applyWaiterRefs, -1)
			return true
		}
	}
	return false
}

// notifyWaiter wakes the oldest waiter for key, if any.
func notifyWaiter(m map[string][]chan struct{}, key string) {
	if atomic.LoadInt32(&applyWaiterRefs) == 0 {
		return
	}
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	list, ok := m[key]
	if !ok {
		return
	}
	close(list[0])
	if len(list) == 1 {
		delete(m, key)
	} else {
		m[key] = list[1:]
	}
	atomic.AddInt32(&applyWaiterRefs, -1)
}

// waitApplied waits for ch to be closed, giving up after applyTimeout or on
// shutdown.  On giving up it unregisters the waiter; if that finds the waiter
// already notified, the proposal was applied after all.
func waitApplied(m map[string][]chan struct{}, key string, ch chan struct{}) error {
	timer := time.NewTimer(applyTimeout)
	defer timer.Stop()

	var err error
	select {
	case <-ch:
		return nil
	case <-timer.C:
		err = errApplyTimeout
	case <-raftCtx.Done():
		err = errStopped
	case <-stopChan:
		err = errStopped
	}
	if !dropWaiter(m, key, ch) {
		return nil
	}
	return err
}

// proposeAndWait proposes data and waits until the entry has been committed
// and handed to the apply queue.
func proposeAndWait(node raft.Node, data []byte) error {
	key := string(data)
	ch := addWaiter(dataWaiters, key)

	ctx, cancel := context.WithTimeout(raftCtx, proposeTimeout)
	err := node.Propose(ctx, data)
	cancel()
	if err != nil {
		dropWaiter(dataWaiters, key, ch)
		return fmt.Errorf("proposal not accepted: %w", err)
	}

	return waitApplied(dataWaiters, key, ch)
}

// confChangeMu serializes the configuration changes proposed from this node.
// raft accepts one pending change at a time and silently turns a second one
// into an empty entry, so the next change is proposed only once the previous
// one has been applied.
var confChangeMu sync.Mutex

// proposeConfChangeAndWait proposes a configuration change and waits until
// it has been applied.
func proposeConfChangeAndWait(node raft.Node, cc raftpb.ConfChange) error {
	confChangeMu.Lock()
	defer confChangeMu.Unlock()

	key := confWaitKey(cc.Type, cc.NodeID)
	ch := addWaiter(confWaiters, key)

	ctx, cancel := context.WithTimeout(raftCtx, proposeTimeout)
	err := node.ProposeConfChange(ctx, cc)
	cancel()
	if err != nil {
		dropWaiter(confWaiters, key, ch)
		return fmt.Errorf("configuration change not accepted: %w", err)
	}

	return waitApplied(confWaiters, key, ch)
}

// Results of pgraft_enqueue_for_apply_from_go (see pgraft_core.h).
const (
	applyEnqueued = 0
	applyRetry    = 1
	applyTooLarge = -1
)

// applyRetryDelay is how long the Ready loop waits before offering an entry
// to a full apply queue again.
const applyRetryDelay = 10 * time.Millisecond

// maxProposalBytes returns the largest payload that can be proposed: anything
// bigger could be committed but never handed to the apply queue.
func maxProposalBytes() int {
	return int(C.pgraft_apply_max_payload_from_go())
}

// checkProposalSize refuses a payload that the apply queue could not carry.
func checkProposalSize(n int) error {
	if limit := maxProposalBytes(); n > limit {
		return fmt.Errorf("entry of %d bytes exceeds the %d byte limit", n, limit)
	}
	return nil
}

// stopping reports whether the node is being shut down.
func stopping() bool {
	select {
	case <-raftCtx.Done():
		return true
	case <-stopChan:
		return true
	default:
		return false
	}
}

// enqueueForApply hands a committed entry to the C apply queue, waiting for
// room if the queue is full.  It returns false only if the node is shut down
// while waiting, in which case the entry has not been handed over.
//
// The entry is never dropped because the queue is full: that used to happen,
// and appliedIndex was advanced anyway, so the entry was never applied on
// this node and was later compacted out of the log.  Waiting here holds back
// the Ready loop, and so Advance(), until the worker catches up.
func enqueueForApply(entry raftpb.Entry) bool {
	waited := false
	for {
		rc := C.pgraft_enqueue_for_apply_from_go(C.ulonglong(entry.Index),
			(*C.char)(unsafe.Pointer(&entry.Data[0])), C.ulong(len(entry.Data)))

		switch int(rc) {
		case applyEnqueued:
			if waited {
				debugLog("apply queue has room again at entry %d", entry.Index)
			}
			return true
		case applyTooLarge:
			// Every node refuses the same entry, so skipping it keeps the
			// nodes consistent with each other.  It can only have been
			// proposed by a node that does not check the size.
			logError("committed entry %d is %d bytes, more than the apply queue "+
				"accepts (%d); skipping it", entry.Index, len(entry.Data), maxProposalBytes())
			return true
		}

		if !waited {
			debugLog("apply queue full at entry %d, waiting for the worker", entry.Index)
			waited = true
		}
		select {
		case <-raftCtx.Done():
			return false
		case <-stopChan:
			return false
		case <-time.After(applyRetryDelay):
		}
	}
}

// recoverAppliedIndex returns the highest Raft index the local state machine
// has already applied, as recorded by the C layer.
func recoverAppliedIndex() uint64 {
	return uint64(C.pgraft_applied_index_from_go())
}

// Apply committed entry to state machine.  Returns false if the node is shut
// down before the entry could be handed over; appliedIndex is then left where
// it was.
func applyEntry(entry raftpb.Entry) bool {
	debugLog("applying committed entry: index=%d, term=%d, type=%s",
		entry.Index, entry.Term, entry.Type.String())

	// Process different entry types
	switch entry.Type {
	case raftpb.EntryNormal:
		// Apply to PostgreSQL on ALL nodes (leader + followers)
		if len(entry.Data) == 0 {
			atomic.StoreUint64(&appliedIndex, entry.Index)
			return true
		}

		// Hand the committed entry to the C background worker for application
		// to the local node. The worker drains this queue and calls
		// pgraft_apply_entry_to_postgres().  appliedIndex moves only once the
		// queue has accepted the entry.
		if !enqueueForApply(entry) {
			return false
		}
		atomic.StoreUint64(&appliedIndex, entry.Index)
		notifyWaiter(dataWaiters, string(entry.Data))
		debugLog("committed entry %d (%d bytes) enqueued for application",
			entry.Index, len(entry.Data))

	case raftpb.EntryConfChange:
		// Apply configuration change
		var cc raftpb.ConfChange
		if err := cc.Unmarshal(entry.Data); err != nil {
			logError("failed to unmarshal ConfChange: %v", err)
			return true
		}
		applyConfChange(cc)
		atomic.StoreUint64(&appliedIndex, entry.Index)
		notifyWaiter(confWaiters, confWaitKey(cc.Type, cc.NodeID))

	case raftpb.EntryConfChangeV2:
		// Apply configuration change v2
		var cc raftpb.ConfChangeV2
		if err := cc.Unmarshal(entry.Data); err != nil {
			logError("failed to unmarshal ConfChangeV2: %v", err)
			return true
		}
		applyConfChangeV2(cc)
		atomic.StoreUint64(&appliedIndex, entry.Index)
	}
	return true
}

// Apply configuration change
func applyConfChange(cc raftpb.ConfChange) {
	logInfo("applying configuration change: %s node %d", cc.Type.String(), cc.NodeID)

	if raftNode == nil {
		logError("Raft node is nil, cannot apply ConfChange")
		return
	}

	prev := getConfState()
	if cs := raftNode.ApplyConfChange(cc); cs != nil {
		setConfState(*cs)
	}

	// The member's address travels in the change's Context, so every node
	// learns it when the change is applied, not just the node where
	// add_node ran.
	switch cc.Type {
	case raftpb.ConfChangeAddNode, raftpb.ConfChangeAddLearnerNode, raftpb.ConfChangeUpdateNode:
		recordPeerAddress(cc.NodeID, cc.Context)
	}

	updateTransportMembership(prev, getConfState())
}

// Apply configuration change v2
func applyConfChangeV2(cc raftpb.ConfChangeV2) {
	logInfo("applying configuration change with %d steps", len(cc.Changes))

	if raftNode == nil {
		logError("Raft node is nil, cannot apply ConfChangeV2")
		return
	}

	prev := getConfState()
	if cs := raftNode.ApplyConfChange(cc); cs != nil {
		setConfState(*cs)
	}

	// A V2 change has one Context for all of its steps, so it can only
	// carry an address when it adds a single member.
	if len(cc.Changes) == 1 {
		switch cc.Changes[0].Type {
		case raftpb.ConfChangeAddNode, raftpb.ConfChangeAddLearnerNode, raftpb.ConfChangeUpdateNode:
			recordPeerAddress(cc.Changes[0].NodeID, cc.Context)
		}
	}

	updateTransportMembership(prev, getConfState())
}

// recordPeerAddress stores the peer address carried in a configuration
// change's Context.
func recordPeerAddress(id uint64, context []byte) {
	if len(context) == 0 {
		return
	}
	addr := string(context)
	if _, _, err := net.SplitHostPort(addr); err != nil {
		logWarning("ignoring malformed address %q for node %d: %v", addr, id, err)
		return
	}

	nodesMutex.Lock()
	old, known := nodes[id]
	nodes[id] = addr
	nodesMutex.Unlock()

	if !known || old != addr {
		logInfo("node %d is at %s", id, addr)
	}
}

// dropPeer forgets a member that has left the configuration: its connection,
// its address and its activity record.  This node itself is never dropped.
func dropPeer(id uint64) {
	if id == raftConfig.ID {
		logInfo("this node (%d) has been removed from the cluster", id)
		return
	}

	connMutex.Lock()
	if mc, ok := connections[id]; ok {
		if mc.Conn != nil {
			mc.Conn.Close()
		}
		delete(connections, id)
	}
	connMutex.Unlock()

	nodesMutex.Lock()
	delete(nodes, id)
	nodesMutex.Unlock()

	peerLastHeardMutex.Lock()
	delete(peerLastHeard, id)
	peerLastHeardMutex.Unlock()
}

// updateTransportMembership brings the transport in line with a new
// configuration: members that were in prev but are not in cur have left, so
// their connections and addresses are dropped.  The member addresses are then
// saved, so that a restart can still reach members whose configuration
// change has been compacted out of the log.
func updateTransportMembership(prev, cur raftpb.ConfState) {
	now := confMembers(cur)
	for id := range confMembers(prev) {
		if !now[id] {
			logInfo("node %d has left the configuration", id)
			dropPeer(id)
		}
	}

	if err := saveMembers(cur); err != nil {
		logError("cannot save the member addresses: %v", err)
	}
}

// confMembers returns every node in a configuration: voters, learners, and
// both sides of a joint configuration.
func confMembers(cs raftpb.ConfState) map[uint64]bool {
	m := make(map[uint64]bool)
	for _, list := range [][]uint64{cs.Voters, cs.Learners, cs.VotersOutgoing, cs.LearnersNext} {
		for _, id := range list {
			m[id] = true
		}
	}
	return m
}

// sortedMembers returns the members of a configuration in ID order.
func sortedMembers(cs raftpb.ConfState) []uint64 {
	var ids []uint64
	for id := range confMembers(cs) {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// membersPath is the file holding the address of every member.
func membersPath() string {
	return filepath.Join(raftStorage.dataDir, fmt.Sprintf("node_%d_members.json", raftStorage.nodeID))
}

// saveMembers writes the address of every member of cs to the members file.
func saveMembers(cs raftpb.ConfState) error {
	addrs := make(map[string]string)
	nodesMutex.RLock()
	for id := range confMembers(cs) {
		if addr, ok := nodes[id]; ok {
			addrs[strconv.FormatUint(id, 10)] = addr
		}
	}
	nodesMutex.RUnlock()

	data, err := json.Marshal(addrs)
	if err != nil {
		return err
	}

	path := membersPath()
	tmp := path + ".tmp"
	if err := writeFileSync(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(raftStorage.dataDir)
}

// loadMembers reads the members file.  A missing file is not an error; the
// map is then nil.
func loadMembers() (map[uint64]string, error) {
	data, err := os.ReadFile(membersPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %v", membersPath(), err)
	}

	members := make(map[uint64]string, len(raw))
	for k, v := range raw {
		id, err := strconv.ParseUint(k, 10, 64)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("%s: bad node id %q", membersPath(), k)
		}
		members[id] = v
	}
	return members, nil
}

// startNetworkServer accepts peer connections until raft is stopped.
func startNetworkServer(listener net.Listener) {
	ctx, stop := raftCtx, stopChan
	go func() {
		select {
		case <-ctx.Done():
		case <-stop:
		}
		listener.Close()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			logWarning("Failed to accept connection: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go handleIncomingConnection(conn)
	}
}

// Handle incoming connection from a peer
func handleIncomingConnection(conn net.Conn) {
	setPeerKeepAlive(conn)
	remoteAddr := conn.RemoteAddr().String()

	conn.SetDeadline(time.Now().Add(peerFrameTimeout))
	id, err := acceptHandshake(conn)
	conn.SetDeadline(time.Time{})
	if err != nil {
		logWarning("rejecting peer connection from %s: %v", remoteAddr, err)
		conn.Close()
		return
	}

	debugLog("authenticated connection from node %d at %s", id, remoteAddr)

	// The peer dials only when it has no connection to us, so whatever we
	// hold for it is stale: replace it.
	registerConn(id, conn)
	handleConnectionMessages(id, conn)
}

// Peer authentication.
//
// Every connection starts with a challenge-response handshake keyed by
// pgraft.initial_cluster_token, in which each side proves that it knows the
// token without sending it:
//
//	dialer   -> acceptor  magic, dialer ID, dialer nonce
//	acceptor -> dialer    acceptor nonce, HMAC("accept", ids, nonces)
//	dialer   -> acceptor  HMAC("dial", ids, nonces)
//
// The MACs cover both node IDs and both nonces, so a handshake cannot be
// replayed, and the dialer also checks that it reached the node it meant to.
// Once a connection is authenticated, every message on it must come from
// the authenticated peer and be addressed to this node.
const (
	peerMagic     = "PGRF"
	peerProtoVer  = 1
	peerNonceSize = 16
)

var (
	peerAuthKey    []byte
	peerListenHost string
)

// derivePeerAuthKey turns the cluster token into the HMAC key.
func derivePeerAuthKey(token string) []byte {
	sum := sha256.Sum256([]byte("pgraft peer authentication\x00" + token))
	return sum[:]
}

func peerMAC(role string, dialer, acceptor uint64, dialerNonce, acceptorNonce []byte) []byte {
	mac := hmac.New(sha256.New, peerAuthKey)
	mac.Write([]byte(role))
	var ids [16]byte
	binary.BigEndian.PutUint64(ids[:8], dialer)
	binary.BigEndian.PutUint64(ids[8:], acceptor)
	mac.Write(ids[:])
	mac.Write(dialerNonce)
	mac.Write(acceptorNonce)
	return mac.Sum(nil)
}

func newNonce() ([]byte, error) {
	nonce := make([]byte, peerNonceSize)
	_, err := rand.Read(nonce)
	return nonce, err
}

// dialHandshake authenticates a connection this node dialed to node peer.
func dialHandshake(conn net.Conn, peer uint64) error {
	self := raftConfig.ID
	nonce, err := newNonce()
	if err != nil {
		return err
	}

	hello := make([]byte, 0, len(peerMagic)+1+8+peerNonceSize)
	hello = append(hello, peerMagic...)
	hello = append(hello, peerProtoVer)
	hello = binary.BigEndian.AppendUint64(hello, self)
	hello = append(hello, nonce...)
	if _, err := conn.Write(hello); err != nil {
		return err
	}

	reply := make([]byte, peerNonceSize+sha256.Size)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	theirNonce, theirMAC := reply[:peerNonceSize], reply[peerNonceSize:]
	if !hmac.Equal(theirMAC, peerMAC("accept", self, peer, nonce, theirNonce)) {
		return fmt.Errorf("node %d failed authentication (wrong node, or a different pgraft.initial_cluster_token)", peer)
	}

	_, err = conn.Write(peerMAC("dial", self, peer, nonce, theirNonce))
	return err
}

// acceptHandshake authenticates an incoming connection and returns the ID of
// the peer on the other end.
func acceptHandshake(conn net.Conn) (uint64, error) {
	self := raftConfig.ID

	hello := make([]byte, len(peerMagic)+1+8+peerNonceSize)
	if _, err := io.ReadFull(conn, hello); err != nil {
		return 0, err
	}
	if string(hello[:len(peerMagic)]) != peerMagic || hello[len(peerMagic)] != peerProtoVer {
		return 0, errors.New("not a pgraft peer, or an incompatible version")
	}
	peer := binary.BigEndian.Uint64(hello[len(peerMagic)+1:])
	theirNonce := hello[len(peerMagic)+1+8:]
	if peer == 0 || peer == self {
		return 0, fmt.Errorf("invalid node ID %d", peer)
	}

	nonce, err := newNonce()
	if err != nil {
		return 0, err
	}
	reply := append(append([]byte(nil), nonce...), peerMAC("accept", peer, self, theirNonce, nonce)...)
	if _, err := conn.Write(reply); err != nil {
		return 0, err
	}

	proof := make([]byte, sha256.Size)
	if _, err := io.ReadFull(conn, proof); err != nil {
		return 0, err
	}
	if !hmac.Equal(proof, peerMAC("dial", peer, self, theirNonce, nonce)) {
		return 0, fmt.Errorf("peer claiming to be node %d failed authentication", peer)
	}
	return peer, nil
}

// handleConnectionMessages reads frames from a peer connection until it fails.
//
// Waiting for the next frame has no deadline: a connection between two
// followers carries no traffic at all, and that is not a fault.  Dead peers
// are found by TCP keepalive and by write errors.  Once a frame has started,
// though, the rest of it must arrive within peerFrameTimeout, and any error
// part-way through a frame drops the connection: the stream cannot be
// resynchronized, and reading on would take payload bytes for a length.
func handleConnectionMessages(nodeID uint64, conn net.Conn) {
	defer func() {
		dropConn(nodeID, conn)
		if shouldDial(nodeID) && !stopping() {
			requestReconnect(nodeID)
		}
	}()

	for {
		conn.SetReadDeadline(time.Time{})
		var msgLen uint32
		if err := readUint32(conn, &msgLen); err != nil {
			if !stopping() {
				debugLog("connection to node %d closed: %v", nodeID, err)
			}
			return
		}
		if msgLen == 0 || msgLen > maxRaftMessageBytes {
			logWarning("node %d announced a %d byte frame (max %d), dropping connection",
				nodeID, msgLen, maxRaftMessageBytes)
			return
		}

		conn.SetReadDeadline(time.Now().Add(peerFrameTimeout))
		data := make([]byte, msgLen)
		if _, err := io.ReadFull(conn, data); err != nil {
			logWarning("incomplete frame from node %d, dropping connection: %v", nodeID, err)
			return
		}

		var msg raftpb.Message
		if err := msg.Unmarshal(data); err != nil {
			logWarning("malformed message from node %d, dropping connection: %v", nodeID, err)
			return
		}

		// The connection is authenticated as nodeID, so that is the only
		// sender a message on it may claim to be, and it has to be for us.
		if msg.From != nodeID || msg.To != raftConfig.ID {
			logWarning("message on node %d's connection claims to be from %d to %d, dropping connection",
				nodeID, msg.From, msg.To)
			return
		}

		debugLog("received %s from node %d (term %d)", msg.Type, nodeID, msg.Term)
		notePeerHeard(msg.From)

		select {
		case messageChan <- msg:
		default:
			logWarning("Message channel full, dropping message from node %d", nodeID)
		}
	}
}

// Load and connect to configured peers
func loadAndConnectToPeers() {
	logInfo("INFO - Starting peer discovery process")

	// Start peer discovery in a separate goroutine to avoid blocking
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("panic in loadAndConnectToPeers goroutine: %v", r)
			}
		}()

		// Add timeout to ensure function completes
		done := make(chan bool, 1)
		go func() {
			// Load configuration from file
			config, err := loadConfiguration()
			if err != nil {
				logWarning("Failed to load configuration: %v", err)
				done <- true
				return
			}

			// Parse peer addresses
			peerAddresses := parsePeerAddresses(config.PeerAddresses)
			logInfo("Found %d configured peer addresses", len(peerAddresses))

			// Connect to each peer
			for i, peerAddr := range peerAddresses {
				nodeID := uint64(i + 1) // Node IDs: 1, 2, 3

				// Skip self-connection (current node is 1)
				if nodeID == 1 {
					logInfo("Skipping self-connection to node %d (%s)", nodeID, peerAddr)
					continue
				}

				// Check if connection already exists
				connMutex.Lock()
				_, exists := connections[nodeID]
				connMutex.Unlock()

				if exists {
					logInfo("Connection to node %d already exists, skipping", nodeID)
					continue
				}

				// Start connection in a separate goroutine to avoid blocking
				go establishConnectionWithRetry(nodeID, peerAddr)
			}
			logInfo("INFO - Peer discovery process completed")
			done <- true
		}()

		// Wait for completion or timeout
		select {
		case <-done:
			logInfo("INFO - Peer discovery completed successfully")
		case <-time.After(5 * time.Second):
			logInfo("WARNING - Peer discovery timed out after 5 seconds")
		}
	}()

	logInfo("INFO - Peer discovery goroutine started")
}

// Establish connection with retry logic
func establishConnectionWithRetry(nodeID uint64, peerAddr string) {
	// Check if connection already exists before attempting
	connMutex.Lock()
	_, exists := connections[nodeID]
	connMutex.Unlock()

	if exists {
		logInfo("Connection to node %d already exists, skipping retry", nodeID)
		return
	}

	// Start retry logic in a separate goroutine to avoid blocking
	go func() {
		maxRetries := 5
		retryDelay := 2 * time.Second

		for attempt := 0; attempt < maxRetries; attempt++ {
			err := connectToPeer(nodeID, peerAddr)
			if err == nil {
				logInfo("Successfully connected to peer %s (node %d)", peerAddr, nodeID)
				return
			}

			log.Printf("pgraft: WARNING - Failed to connect to peer %s (node %d, attempt %d/%d): %v",
				peerAddr, nodeID, attempt+1, maxRetries, err)

			if attempt < maxRetries-1 {
				time.Sleep(retryDelay)
				retryDelay *= 2 // Exponential backoff
			}
		}

		logError("failed to connect to peer %s (node %d) after %d attempts",
			peerAddr, nodeID, maxRetries)
	}()
}

// connectToPeer dials a peer and starts reading from the new connection.  It
// does nothing if a connection to the peer already exists or is being made.
func connectToPeer(nodeID uint64, peerAddr string) error {
	if !shouldDial(nodeID) {
		return fmt.Errorf("node %d dials this node, not the other way round", nodeID)
	}

	connMutex.Lock()
	if _, ok := connections[nodeID]; ok || dialing[nodeID] {
		connMutex.Unlock()
		return nil
	}
	dialing[nodeID] = true
	connMutex.Unlock()
	defer func() {
		connMutex.Lock()
		delete(dialing, nodeID)
		connMutex.Unlock()
	}()

	dialer := net.Dialer{Timeout: peerDialTimeout, KeepAliveConfig: peerKeepAliveConfig}
	conn, err := dialer.Dial("tcp", peerAddr)
	if err != nil {
		return fmt.Errorf("failed to dial %s: %v", peerAddr, err)
	}

	conn.SetDeadline(time.Now().Add(peerFrameTimeout))
	err = dialHandshake(conn, nodeID)
	conn.SetDeadline(time.Time{})
	if err != nil {
		conn.Close()
		logWarning("cannot authenticate with node %d at %s: %v", nodeID, peerAddr, err)
		return err
	}

	registerConn(nodeID, conn)
	logInfo("connected to node %d at %s", nodeID, peerAddr)

	go handleConnectionMessages(nodeID, conn)
	return nil
}

// Peer connections.
//
// There is exactly one connection per pair of members, and it is used in
// both directions.  The member with the lower ID dials it; the other only
// accepts.  When both sides dialed, each accepted connection replaced and
// closed the one the other side had just dialed, and two nodes that dialed
// each other at the same moment could end up with no working connection,
// over and over.
const (
	peerDialTimeout    = 2 * time.Second
	peerFrameTimeout   = 10 * time.Second
	peerRedialInterval = time.Second
)

// peerKeepAliveConfig makes TCP notice a peer that has gone away without
// closing its socket, since idle connections have no read deadline.
var peerKeepAliveConfig = net.KeepAliveConfig{
	Enable:   true,
	Idle:     5 * time.Second,
	Interval: 5 * time.Second,
	Count:    3,
}

// dialing holds the peers a connection is being dialed to.  Guarded by
// connMutex, like connections.
var dialing = make(map[uint64]bool)

// shouldDial says whether this node is the one that dials node id.
func shouldDial(id uint64) bool {
	return raftConfig != nil && raftConfig.ID < id
}

// peersToDial returns the address of every known peer this node dials.
func peersToDial() map[uint64]string {
	peers := make(map[uint64]string)
	nodesMutex.RLock()
	for id, addr := range nodes {
		if shouldDial(id) {
			peers[id] = addr
		}
	}
	nodesMutex.RUnlock()
	return peers
}

func setPeerKeepAlive(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetKeepAliveConfig(peerKeepAliveConfig)
	}
}

// registerConn makes conn the connection for node id, closing the one it
// replaces, if any.
func registerConn(id uint64, conn net.Conn) {
	connMutex.Lock()
	old := connections[id]
	connections[id] = &ManagedConnection{Conn: conn}
	connMutex.Unlock()

	if old != nil && old.Conn != nil && old.Conn != conn {
		old.Conn.Close()
	}
}

// dropConn closes conn and forgets it, but only if it is still the
// connection for node id: a newer connection that has replaced it in the
// meantime must not be thrown away.
func dropConn(id uint64, conn net.Conn) {
	conn.Close()
	connMutex.Lock()
	if mc, ok := connections[id]; ok && mc.Conn == conn {
		delete(connections, id)
	}
	connMutex.Unlock()
}

// Configuration structure
type PGRaftConfig struct {
	PeerAddresses string
	LogLevel      string
	Port          int
}

// Load configuration from file
func loadConfiguration() (*PGRaftConfig, error) {
	config := &PGRaftConfig{
		PeerAddresses: "",
		LogLevel:      "info",
		Port:          7400,
	}

	// Try to read from common configuration locations
	configPaths := []string{
		"/Users/ibrarahmed/pgelephant/pge/ram/conf/pgraft.conf",
		"/etc/pgraft/pgraft.conf",
		"./pgraft.conf",
	}

	for _, path := range configPaths {
		if data, err := os.ReadFile(path); err == nil {
			logInfo("Loading configuration from %s", path)
			return parseConfigurationFile(string(data)), nil
		}
	}

	logInfo("WARNING - No configuration file found, using defaults")
	return config, nil
}

// Parse configuration file content
func parseConfigurationFile(content string) *PGRaftConfig {
	config := &PGRaftConfig{
		PeerAddresses: "",
		LogLevel:      "info",
		Port:          7400,
	}

	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])

		switch key {
		case "raft_peer_addresses":
			config.PeerAddresses = value
		case "raft_log_level":
			config.LogLevel = value
		case "raft_port":
			if port, err := strconv.Atoi(value); err == nil {
				config.Port = port
			}
		}
	}

	return config
}

// Parse peer addresses from configuration string
func parsePeerAddresses(peerAddressesStr string) []string {
	if peerAddressesStr == "" {
		return []string{}
	}

	addresses := strings.Split(peerAddressesStr, ",")
	var result []string

	for _, addr := range addresses {
		addr = strings.TrimSpace(addr)
		if addr != "" {
			result = append(result, addr)
		}
	}

	return result
}

// ============================================================================
// REPLICATION FUNCTIONS - Using etcd-io/raft patterns
// ============================================================================

//export pgraft_go_replicate_log_entry
func pgraft_go_replicate_log_entry(data *C.char, dataLen C.int) C.int {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if raftNode == nil {
		return C.int(0)
	}

	// Convert C data to Go
	goData := C.GoBytes(unsafe.Pointer(data), dataLen)

	if err := checkProposalSize(len(goData)); err != nil {
		recordError(fmt.Errorf("cannot replicate log entry: %w", err))
		return C.int(0)
	}

	// Propose the log entry for replication
	ctx, cancel := context.WithTimeout(raftCtx, 5*time.Second)
	defer cancel()

	err := raftNode.Propose(ctx, goData)
	if err != nil {
		recordError(fmt.Errorf("failed to propose log entry: %w", err))
		return C.int(0)
	}

	logInfo("proposed log entry for replication, size: %d bytes", len(goData))
	return C.int(1)
}

//export pgraft_go_get_replication_status
func pgraft_go_get_replication_status() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	replicationState.replicationMutex.RLock()
	defer replicationState.replicationMutex.RUnlock()

	status := map[string]interface{}{
		"last_applied_index":  replicationState.lastAppliedIndex,
		"last_snapshot_index": replicationState.lastSnapshotIndex,
		"replication_lag_ms":  replicationState.replicationLag.Milliseconds(),
		"is_leader":           pgraft_go_get_leader() != 0,
		"committed_index":     atomic.LoadUint64(&committedIndex),
		"applied_index":       atomic.LoadUint64(&appliedIndex),
	}

	jsonData, err := json.Marshal(status)
	if err != nil {
		recordError(fmt.Errorf("failed to marshal replication status: %w", err))
		return C.CString("{}")
	}

	return C.CString(string(jsonData))
}

// snapshotThreshold is how many applied entries may accumulate past the last
// snapshot before we take a new one and compact the log behind it. Set from
// pgraft.snapshot_count at init.
var snapshotThreshold uint64 = defaultSnapshotThreshold

const defaultSnapshotThreshold = 10000

// snapshotLastIndex is the index of the most recent snapshot we created.
var snapshotLastIndex uint64

// latestConfState is the configuration raft currently holds, captured from the
// *raftpb.ConfState that ApplyConfChange returns.
//
// A snapshot MUST record the real voter set: once the log behind it is
// compacted, snapshot metadata is the only place a restarting node can recover
// the configuration from. Snapshotting with an empty ConfState would leave the
// node with no voters and no way to rejoin.
//
// Written by the Ready-processing goroutine, read from others, under
// confStateMu.
var (
	latestConfState raftpb.ConfState
	confStateMu     sync.RWMutex
)

// getConfState returns a copy of the configuration raft currently holds.
func getConfState() raftpb.ConfState {
	confStateMu.RLock()
	defer confStateMu.RUnlock()

	cs := latestConfState
	cs.Voters = append([]uint64(nil), cs.Voters...)
	cs.Learners = append([]uint64(nil), cs.Learners...)
	cs.VotersOutgoing = append([]uint64(nil), cs.VotersOutgoing...)
	cs.LearnersNext = append([]uint64(nil), cs.LearnersNext...)
	return cs
}

// setConfState records the configuration raft now holds.
func setConfState(cs raftpb.ConfState) {
	confStateMu.Lock()
	latestConfState = cs
	confStateMu.Unlock()
}

// currentConfState returns the best configuration we know, preferring what
// raft handed us over what storage reports.
func currentConfState() (raftpb.ConfState, bool) {
	if cs := getConfState(); len(cs.Voters) > 0 {
		return cs, true
	}

	_, confState, err := raftStorage.InitialState()
	if err != nil {
		logError("failed to read conf state from storage: %v", err)
		return raftpb.ConfState{}, false
	}

	return confState, len(confState.Voters) > 0
}

// maybeCompactLog snapshots the state machine and truncates the log behind it
// once snapshotThreshold entries have been applied since the last snapshot.
//
// Called only from processReady (the single Ready consumer), so it needs no
// locking of its own beyond what the storage provides.
func maybeCompactLog() {
	applied := atomic.LoadUint64(&appliedIndex)

	if snapshotThreshold == 0 || applied < snapshotLastIndex+snapshotThreshold {
		return
	}

	confState, ok := currentConfState()
	if !ok {
		logWarning("skipping snapshot at index %d: no configuration known yet", applied)
		return
	}

	snapshot, err := raftStorage.CreateSnapshot(applied, &confState, nil)
	if err != nil {
		if err == raft.ErrSnapOutOfDate {
			return
		}
		logError("failed to create snapshot at index %d: %v", applied, err)
		return
	}

	snapshotLastIndex = snapshot.Metadata.Index

	replicationState.replicationMutex.Lock()
	replicationState.lastSnapshotIndex = snapshot.Metadata.Index
	replicationState.replicationMutex.Unlock()

	// Keep a small tail of entries so a slightly lagging follower can still be
	// caught up with an append rather than a full snapshot transfer.
	const keepEntries = 1000

	if snapshot.Metadata.Index > keepEntries {
		compactIndex := snapshot.Metadata.Index - keepEntries
		if err := raftStorage.Compact(compactIndex); err != nil &&
			err != raft.ErrCompacted {
			logError("failed to compact log to index %d: %v", compactIndex, err)
			return
		}
		logInfo("snapshotted at index %d and compacted log to %d",
			snapshot.Metadata.Index, compactIndex)
	} else {
		logInfo("snapshotted at index %d", snapshot.Metadata.Index)
	}
}

//export pgraft_go_create_snapshot
func pgraft_go_create_snapshot() *C.char {
	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if raftNode == nil {
		return C.CString("")
	}

	// Snapshot at the applied index with the configuration raft actually holds.
	// Using committedIndex (read non-atomically) and a hand-built voter list
	// from getClusterNodes() could both claim to have applied entries we have
	// not, and record a voter set that does not match reality.
	confState, ok := currentConfState()
	if !ok {
		recordError(fmt.Errorf("cannot snapshot: no configuration known yet"))
		return C.CString("")
	}

	snapshot, err := raftStorage.CreateSnapshot(atomic.LoadUint64(&appliedIndex),
		&confState, nil)

	if err != nil {
		recordError(fmt.Errorf("failed to create snapshot: %w", err))
		return C.CString("")
	}

	// Update replication state
	replicationState.replicationMutex.Lock()
	replicationState.lastSnapshotIndex = snapshot.Metadata.Index
	replicationState.replicationMutex.Unlock()

	// Serialize snapshot for return
	snapshotData, err := json.Marshal(map[string]interface{}{
		"index":     snapshot.Metadata.Index,
		"term":      snapshot.Metadata.Term,
		"data":      string(snapshot.Data),
		"timestamp": time.Now().Unix(),
	})

	if err != nil {
		recordError(fmt.Errorf("failed to marshal snapshot: %w", err))
		return C.CString("")
	}

	logInfo("created snapshot at index %d", snapshot.Metadata.Index)
	return C.CString(string(snapshotData))
}

//export pgraft_go_apply_snapshot
func pgraft_go_apply_snapshot(snapshotData *C.char) C.int {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_apply_snapshot: %v", r)
		}
	}()

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if raftNode == nil {
		return C.int(0)
	}

	// Parse snapshot data
	var snapshotInfo map[string]interface{}
	err := json.Unmarshal([]byte(C.GoString(snapshotData)), &snapshotInfo)
	if err != nil {
		recordError(fmt.Errorf("failed to parse snapshot data: %w", err))
		return C.int(0)
	}

	// Validate all fields with checked type assertions rather than blind
	// assertions, which would panic across the cgo boundary (crashing the
	// backend) on a malformed or partial snapshot.
	dataStr, ok := snapshotInfo["data"].(string)
	if !ok {
		recordError(fmt.Errorf("snapshot missing/invalid 'data' field"))
		return C.int(0)
	}
	indexF, ok := snapshotInfo["index"].(float64)
	if !ok {
		recordError(fmt.Errorf("snapshot missing/invalid 'index' field"))
		return C.int(0)
	}
	termF, ok := snapshotInfo["term"].(float64)
	if !ok {
		recordError(fmt.Errorf("snapshot missing/invalid 'term' field"))
		return C.int(0)
	}

	// Create snapshot from data
	snapshot := raftpb.Snapshot{
		Data: []byte(dataStr),
		Metadata: raftpb.SnapshotMetadata{
			Index: uint64(indexF),
			Term:  uint64(termF),
		},
	}

	// Apply snapshot to storage
	err = raftStorage.ApplySnapshot(snapshot)
	if err != nil {
		recordError(fmt.Errorf("failed to apply snapshot: %w", err))
		return C.int(0)
	}

	// Update replication state
	replicationState.replicationMutex.Lock()
	replicationState.lastSnapshotIndex = snapshot.Metadata.Index
	replicationState.lastAppliedIndex = snapshot.Metadata.Index
	replicationState.replicationMutex.Unlock()

	logInfo("applied snapshot at index %d", snapshot.Metadata.Index)
	return C.int(1)
}

//export pgraft_go_replicate_to_node
func pgraft_go_replicate_to_node(nodeID C.uint64_t, data *C.char, dataLen C.int) C.int {
	// Replication of application data MUST go through the leader's Raft log
	// via Propose (see pgraft_go_replicate_log_entry). This function used to
	// hand-craft a MsgApp with a fabricated index/term and inject it directly
	// into the message stream, which bypasses raft's log-matching invariants
	// and can diverge peer logs. It is unsupported; callers should use
	// pgraft_go_replicate_log_entry instead.
	_ = nodeID
	_ = data
	_ = dataLen
	logWarning("pgraft_go_replicate_to_node is unsupported; use pgraft_go_replicate_log_entry (Propose-based)")
	return C.int(0)
}

//export pgraft_go_get_replication_lag
func pgraft_go_get_replication_lag() C.double {
	replicationState.replicationMutex.RLock()
	defer replicationState.replicationMutex.RUnlock()

	// Calculate replication lag based on committed vs applied index
	lag := float64(atomic.LoadUint64(&committedIndex) - replicationState.lastAppliedIndex)

	// Update replication lag duration
	replicationState.replicationLag = time.Duration(lag) * time.Millisecond

	return C.double(lag)
}

//export pgraft_go_sync_replication
func pgraft_go_sync_replication() C.int {
	// Intentionally does NOT read raftNode.Ready() or call Advance().
	//
	// The single owner of the Ready() channel is processReady() (see
	// pgraft_go_start). This function previously stole a Ready struct here and
	// called Advance() for it, corrupting raft's unstable-log bookkeeping and
	// dropping the messages/entries that the real loop never saw. Replication
	// is driven entirely by the normal Ready-processing loop, so this is now a
	// no-op retained for API compatibility.
	return C.int(1)
}

func getCurrentTerm() uint64 {
	// Get current term from storage
	hs, _, _ := raftStorage.InitialState()
	return hs.Term
}

// requestReconnect enqueues a reconnection request without ever blocking the
// caller. The Ready-processing loop calls sendMessage (which requests
// reconnects); a blocking send on a full reconnectChan would stall Raft
// entirely, so drop the request instead (the connection monitor's periodic
// pass will retry).
func requestReconnect(nodeID uint64) {
	select {
	case reconnectChan <- nodeID:
	default:
		logWarning("reconnect channel full, dropping reconnect request for node %d", nodeID)
	}
}

// deliverMessage sends a raft message and tells raft how it went.
//
// raft has to hear about failures.  A follower that was sent a snapshot stays
// in the snapshot state, with replication to it paused, until raft is told
// the snapshot finished or failed; nothing else ends that state short of a
// leadership change.  ReportUnreachable lets raft drop a follower it cannot
// reach back to probing instead of streaming appends into the void.
func deliverMessage(msg raftpb.Message) {
	err := sendMessage(msg)

	if msg.To == raftConfig.ID {
		return
	}
	if err != nil {
		debugLog("cannot send %s to node %d: %v", msg.Type, msg.To, err)
		raftNode.ReportUnreachable(msg.To)
	}
	if msg.Type == raftpb.MsgSnap {
		if err != nil {
			logWarning("snapshot at index %d could not be sent to node %d: %v",
				msg.Snapshot.Metadata.Index, msg.To, err)
			raftNode.ReportSnapshot(msg.To, raft.SnapshotFailure)
		} else {
			logInfo("sent snapshot at index %d to node %d",
				msg.Snapshot.Metadata.Index, msg.To)
			raftNode.ReportSnapshot(msg.To, raft.SnapshotFinish)
		}
	}
}

// sendMessage sends a Raft message to a peer, returning an error if it could
// not be written to the peer's connection.
func sendMessage(msg raftpb.Message) error {
	logInfo("Sending message to node %d: type=%s", msg.To, msg.Type)

	// Avoid sending messages to self
	if msg.To == raftConfig.ID {
		logInfo("Skipping sending message to self (node %d)", msg.To)
		raftNode.Step(raftCtx, msg) // Process message locally for self
		return nil
	}

	nodesMutex.RLock()
	address, ok := nodes[msg.To]
	nodesMutex.RUnlock()

	if !ok {
		logWarning("Attempted to send message to unknown node %d", msg.To)
		return fmt.Errorf("no address known for node %d", msg.To)
	}

	connMutex.RLock()
	managedConn, connExists := connections[msg.To]
	connMutex.RUnlock()

	if !connExists || managedConn.Conn == nil {
		// Ask for a connection if it is ours to dial; otherwise the peer
		// will dial us.
		if shouldDial(msg.To) {
			requestReconnect(msg.To)
		}
		return fmt.Errorf("not connected to node %d (%s)", msg.To, address)
	}

	data, err := msg.Marshal()
	if err != nil {
		logError("Failed to marshal Raft message for node %d: %v", msg.To, err)
		return err
	}

	managedConn.Mutex.Lock() // Protect writes to this specific connection
	defer managedConn.Mutex.Unlock()

	// Bound the write.  sendMessage is called synchronously from processReady,
	// so a peer that has gone away without closing its socket would otherwise
	// block the Ready loop - and therefore all Raft progress - forever.
	if err := managedConn.Conn.SetWriteDeadline(time.Now().Add(peerWriteTimeout)); err != nil {
		logWarning("could not set write deadline for node %d: %v", msg.To, err)
	}

	// Send message length first (4 bytes, big-endian)
	if err := writeUint32(managedConn.Conn, uint32(len(data))); err != nil {
		logError("Failed to write message length to node %d (%s): %v", msg.To, address, err)
		dropConn(msg.To, managedConn.Conn)
		return err
	}

	// Then send the message data
	if _, err := managedConn.Conn.Write(data); err != nil {
		logError("Failed to write message data to node %d (%s): %v", msg.To, address, err)
		dropConn(msg.To, managedConn.Conn)
		return err
	}

	managedConn.LastActivity = time.Now()
	atomic.AddInt64(&messagesProcessed, 1)
	debugLog("Sent message to node %d (type=%s, from=%d, term=%d)", msg.To, msg.Type.String(), msg.From, msg.Term)
	return nil
}

// processIncomingMessages processes messages from the message channel
func processIncomingMessages() {
	logInfo("INFO - Starting message processing loop")

	for {
		select {
		case <-raftDone:
			logInfo("INFO - Message processing loop stopped")
			return
		case <-raftCtx.Done():
			logInfo("INFO - Message processing loop stopped (context cancelled)")
			return
		case msg := <-messageChan:
			if raftNode == nil {
				logInfo("WARNING - Received message but Raft node is nil")
				continue
			}

			logInfo("processing incoming message: type=%s, from=%d, to=%d, term=%d",
				msg.Type.String(), msg.From, msg.To, msg.Term)

			// Send message to Raft node
			raftNode.Step(raftCtx, msg)

			// Update cluster state based on message type
			switch msg.Type {
			case raftpb.MsgVote, raftpb.MsgVoteResp:
				// Update term if this is a higher term
				if msg.Term > clusterState.CurrentTerm {
					clusterState.CurrentTerm = msg.Term
					logInfo("Updated term to %d", msg.Term)
				}

			case raftpb.MsgHeartbeat, raftpb.MsgHeartbeatResp:
				// Update leader information
				if msg.Type == raftpb.MsgHeartbeat && msg.From != 0 {
					clusterState.LeaderID = msg.From
					clusterState.State = "follower"
					logInfo("Received heartbeat from leader %d", msg.From)
				}
			}

			atomic.AddInt64(&messagesProcessed, 1)
		}
	}
}

// updateSharedMemoryClusterState updates the internal cluster state
func updateSharedMemoryClusterState(leaderID int64, currentTerm int64, state string) {
	raftMutex.Lock()
	defer raftMutex.Unlock()

	logInfo("Updating internal cluster state: leader=%d, term=%d, state=%s", leaderID, currentTerm, state)

	// Update the internal cluster state
	clusterState.LeaderID = uint64(leaderID)
	clusterState.CurrentTerm = uint64(currentTerm)
	clusterState.State = state

	logInfo("Internal cluster state updated: %+v", clusterState)
}

//export pgraft_go_update_cluster_state
func pgraft_go_update_cluster_state(leaderID C.longlong, currentTerm C.longlong, state *C.char) C.int {
	// This function will be called from C to update the cluster state
	logInfo("pgraft_go_update_cluster_state called: leader=%d, term=%d, state=%s", int64(leaderID), int64(currentTerm), C.GoString(state))

	// Update the internal cluster state
	updateSharedMemoryClusterState(int64(leaderID), int64(currentTerm), C.GoString(state))

	return 0
}

// pgraft_go_start_network_server starts accepting peer connections on the
// host given in pgraft.listen_peer_urls.  The listener is opened before this
// returns, so a port that is already taken is reported as a failure.
//
//export pgraft_go_start_network_server
func pgraft_go_start_network_server(port C.int) C.int {
	if atomic.LoadInt32(&running) == 0 {
		logError("cannot start the peer listener: raft is not running")
		return -1
	}

	addr := net.JoinHostPort(peerListenHost, strconv.Itoa(int(port)))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		logError("cannot listen for peers on %s: %v", addr, err)
		return -1
	}
	logInfo("listening for peers on %s", addr)

	go startNetworkServer(listener)
	return 0
}

//export pgraft_go_trigger_heartbeat
func pgraft_go_trigger_heartbeat() C.int {
	raftMutex.Lock()
	defer raftMutex.Unlock()

	if raftNode == nil {
		logInfo("ERROR - Raft node is nil, cannot trigger heartbeat")
		return -1
	}

	status := raftNode.Status()
	if status.RaftState != raft.StateLeader {
		logInfo("WARNING - Not leader, cannot trigger heartbeat")
		return -1
	}

	// NOTE: Do NOT Propose() a data entry here. etcd/raft already emits
	// heartbeats to followers automatically on each Tick() while this node is
	// leader. Proposing a "heartbeat" byte string would append a bogus entry
	// to the replicated log on every call (~1/sec), which now that committed
	// entries are actually applied would spam parse failures and bloat the
	// log. Leadership is confirmed above; heartbeats are handled by the tick.
	return 0
}

// connectionMonitor keeps a connection open to every peer this node dials:
// at once when asked through reconnectChan, and on a periodic sweep that
// also covers peers nothing has needed to talk to yet.
func connectionMonitor() {
	ticker := time.NewTicker(peerRedialInterval)
	defer ticker.Stop()

	dial := func(id uint64) {
		nodesMutex.RLock()
		addr, ok := nodes[id]
		nodesMutex.RUnlock()
		if !ok || !shouldDial(id) {
			return
		}
		go func() {
			if err := connectToPeer(id, addr); err != nil {
				debugLog("cannot connect to node %d at %s: %v", id, addr, err)
			}
		}()
	}

	for {
		select {
		case <-raftCtx.Done():
			return
		case <-stopChan:
			return
		case id := <-reconnectChan:
			dial(id)
		case <-ticker.C:
			for id := range peersToDial() {
				connMutex.RLock()
				_, connected := connections[id]
				connMutex.RUnlock()
				if !connected {
					dial(id)
				}
			}
		}
	}
}

// Key/Value log entry structure (must match C struct)
type kvLogEntry struct {
	OpType    int32
	Key       [256]byte
	Value     [1024]byte
	Timestamp int64
	ClientID  [64]byte
}

// Check if the data represents a key/value log entry
func isKeyValueLogEntry(data []byte) bool {
	// A key/value log entry has a specific minimum size
	expectedSize := 4 + 256 + 1024 + 8 + 64 // OpType + Key + Value + Timestamp + ClientID
	return len(data) == expectedSize
}

// Apply a key/value log entry using C function
func applyKeyValueLogEntry(data []byte, logIndex uint64) {
	logInfo("Applying key/value log entry (size=%d, index=%d)", len(data), logIndex)

	// Parse the key/value log entry
	if len(data) < 4 {
		logInfo("ERROR - Invalid key/value log entry size")
		return
	}

	var kvEntry kvLogEntry
	if len(data) != int(unsafe.Sizeof(kvEntry)) {
		logError("key/value log entry size mismatch: expected %d, got %d",
			unsafe.Sizeof(kvEntry), len(data))
		return
	}

	// Copy data to struct
	copy((*[unsafe.Sizeof(kvEntry)]byte)(unsafe.Pointer(&kvEntry))[:], data)

	// Extract null-terminated strings
	key := string(bytes.Trim(kvEntry.Key[:], "\x00"))
	value := string(bytes.Trim(kvEntry.Value[:], "\x00"))
	clientID := string(bytes.Trim(kvEntry.ClientID[:], "\x00"))

	logInfo("kv operation - type: %d, key: '%s', value: '%s', client: '%s'",
		kvEntry.OpType, key, value, clientID)

	// Call C function to apply the operation
	cKey := C.CString(key)
	cValue := C.CString(value)
	defer C.free(unsafe.Pointer(cKey))
	defer C.free(unsafe.Pointer(cValue))

	logInfo("Applying KV operation to store: %s=%s (log_index=%d)", key, value, logIndex)
}

//export pgraft_go_log_replicate
func pgraft_go_log_replicate(leaderID C.ulonglong, fromIndex C.ulonglong) C.int {
	logInfo("pgraft_go_log_replicate called with leaderID=%d, fromIndex=%d", leaderID, fromIndex)

	// This function is called when a follower needs to catch up with the leader
	// The actual replication is handled by the Raft library through the message processing loop
	// We just need to ensure the Raft node is properly configured and running

	if raftNode == nil {
		logError("pgraft_go_log_replicate: raft node is not initialized")
		return -1
	}

	// Check if we're a follower and the leader ID matches
	status := raftNode.Status()
	if status.RaftState != raft.StateFollower {
		logInfo("pgraft_go_log_replicate: not a follower (state=%d), ignoring replication request", status.RaftState)
		return 0
	}

	if status.Lead != uint64(leaderID) {
		logInfo("pgraft_go_log_replicate: leader ID mismatch (expected=%d, actual=%d)", leaderID, status.Lead)
		return 0
	}

	// The Raft library will handle the actual log replication through its internal mechanisms
	// We just need to ensure the node is properly connected and processing messages
	logInfo("pgraft_go_log_replicate: replication request acknowledged, Raft will handle it")
	return 0
}

func main() {
	// This is required for building as a shared library
}
