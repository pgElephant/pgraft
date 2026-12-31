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
#include "pgraft_stats_go.h"

// Callback into the pgraft C extension to enqueue a committed Raft entry for
// application by the background worker. Defined in pgraft_go_callbacks.c and
// resolved from the globally-loaded pgraft extension at dlopen time.
extern int pgraft_enqueue_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, const char *data, unsigned long data_len);

// Largest entry that may be proposed (pgraft.max_request_bytes); larger
// proposals are refused.
extern unsigned long pgraft_apply_max_payload_from_go(void);

// pgraft.log_level and pgraft.max_log_entries as they are now; both may
// change on a configuration reload.
extern int pgraft_log_level_from_go(void);
extern unsigned long pgraft_log_keep_entries_from_go(void);

// A slot of the C apply queue carries an entry of up to
// pgraft_apply_inline_payload_from_go() bytes itself.  A larger one is handed
// over as a malloc'd, NUL-terminated copy that the worker frees.
extern unsigned long pgraft_apply_inline_payload_from_go(void);
extern int pgraft_enqueue_large_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, char *data, unsigned long data_len);

// Read back the highest Raft index the C layer has already applied locally, so
// raft can be configured with Applied and skip redelivering that history.
extern unsigned long long pgraft_applied_index_from_go(void);

// Raft snapshots of the state machine (see pgraft_go_callbacks.c): queue the
// restore of a snapshot image in log order with the committed entries, ask
// the worker to serialize the state machine once it has applied an index,
// and collect the image it produced.
extern int pgraft_enqueue_snapshot_restore_from_go(unsigned long long raft_index, char *data, unsigned long data_len);
extern int pgraft_enqueue_snapshot_take_from_go(unsigned long long raft_index);
extern char *pgraft_take_snapshot_from_go(unsigned long long *raft_index, unsigned long *data_len);

// Consistent reads (see readIndexer): note an entry that has nothing to apply
// to the store in order with the committed entries, ask how far the store has
// got through the raft log, and exchange read index requests and answers with
// the backends (see pgraft_read.h).
extern int pgraft_enqueue_position_from_go(unsigned long long raft_index);
extern unsigned long long pgraft_log_position_from_go(void);
extern long long pgraft_revision_from_go(void);
extern unsigned long long pgraft_read_requested_from_go(void);
extern void pgraft_read_served_from_go(unsigned long long served, unsigned long long read_index);

typedef struct pgraft_go_cluster_member {
	char   *name;
	char   *peer_host;
	int		peer_port;
	int		member_id;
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
	int		force_new_cluster;
	char   *name;
	char   *listen_peer_host;
	int		listen_peer_port;
	char   *listen_client_urls;
	char   *advertise_client_urls;
	char   *client_api_cert_file;
	char   *client_api_key_file;
	char   *client_api_trusted_ca_file;
	int		client_api_cert_auth;
	char   *client_api_password_file;
	char   *client_api_access_file;
	int		client_api_max_connections;
	int		client_api_request_timeout;
	int		client_api_metrics;
	int		election_timeout;
	int		heartbeat_interval;
	int		tick_interval;
	int		snapshot_interval;
	int		quota_backend_bytes;
	int		max_request_bytes;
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
	char   *restore_file;
	char   *restore_error;
	char   *restore_digest;
	char   *restore_image;
	unsigned long restore_image_len;
	unsigned long long restore_index;
} pgraft_go_config;
*/
import "C"

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/ioutil"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/confchange"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

// ManagedConnection wraps a net.Conn with a mutex for safe concurrent access.
// It also tracks the last activity time for connection management.
type ManagedConnection struct {
	Conn         net.Conn
	Mutex        sync.Mutex // Protects writes to the connection
	LastActivity time.Time
	Since        time.Time // when it was made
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

// PersistentStorage wraps MemoryStorage with disk persistence: an
// append-only write-ahead log (see "Raft write-ahead log" below).
type PersistentStorage struct {
	*raft.MemoryStorage
	dataDir string
	nodeID  uint64

	mu       sync.Mutex // serializes writers of the log file
	wal      *os.File   // open for appending
	size     int64      // length of the valid log
	broken   error      // set once the log can no longer be trusted
	closed   bool       // set by Close
	received uint64     // number of snapshots stored by SaveReady

	checkpointMu sync.Mutex // held for a whole checkpoint, and taken before mu
}

// StorageState is the layout of the JSON state file that this storage
// replaced; it is read only to migrate an existing node.
type StorageState struct {
	HardState raftpb.HardState `json:"hard_state"`
	Entries   []raftpb.Entry   `json:"entries"`
	Snapshot  *raftpb.Snapshot `json:"snapshot,omitempty"`
}

// maxRaftMessageBytes caps the size of a single length-prefixed frame read
// from a peer, which has authenticated itself by then.  It has to admit the
// largest message raft sends: a MsgSnap, which carries the whole key/value
// store.  One that is sent in chunks (snapshot_transfer.go) has the same
// limit.  The store is kept below 2 GiB (pgraft.quota_backend_bytes), which
// is also as much as one protobuf message can hold.
const maxRaftMessageBytes = math.MaxInt32

// defaultTickIntervalMs is the raft tick interval used when the caller gives
// none.  The interval in force is in raftTimingInForce.
const defaultTickIntervalMs = 100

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

	// Communication channels
	messageChan   chan raftpb.Message // Channel for incoming Raft messages
	stopChan      chan struct{}
	reconnectChan chan uint64 // New channel for reconnection requests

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
	peerActivityWindow time.Duration // follows the election timeout; see activityWindow
)

// activityWindow returns peerActivityWindow.  A reload that changes the
// election timeout changes it while other goroutines read it.
func activityWindow() time.Duration {
	return time.Duration(atomic.LoadInt64((*int64)(&peerActivityWindow)))
}

// setActivityWindow sets peerActivityWindow.
func setActivityWindow(d time.Duration) {
	atomic.StoreInt64((*int64)(&peerActivityWindow), int64(d))
}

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
	return ok && now.Sub(last) <= activityWindow()
}

// Levels of pgraft.log_level, in increasing severity.  They match the
// PGRAFT_LOG_* values in pgraft_guc.h.
const (
	logLevelDebug int32 = iota
	logLevelInfo
	logLevelWarn
	logLevelError
)

// logLevel is the lowest level that is logged.  These messages go straight
// to the server's stderr, so log_min_messages does not filter them.
var logLevel atomic.Int32

func init() {
	logLevel.Store(logLevelInfo)
}

// setLogLevel installs a level, treating a value out of range as info.
func setLogLevel(level int32) {
	if level < logLevelDebug || level > logLevelError {
		level = logLevelInfo
	}
	logLevel.Store(level)
}

// refreshLogLevel reads pgraft.log_level from the C side.
func refreshLogLevel() {
	setLogLevel(int32(C.pgraft_log_level_from_go()))
}

func logEnabled(level int32) bool {
	return level >= logLevel.Load()
}

func logMessage(level string, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("%s:  %s", level, msg)
}

func logInfo(format string, args ...interface{}) {
	if logEnabled(logLevelInfo) {
		logMessage("INFO", format, args...)
	}
}

func logError(format string, args ...interface{}) {
	logMessage("ERROR", format, args...)
}

func logWarning(format string, args ...interface{}) {
	if logEnabled(logLevelWarn) {
		logMessage("WARNING", format, args...)
	}
}

// raftLogger passes the raft library's own messages through pgraft.log_level.
// The library's default logger writes everything from info up to stderr.
type raftLogger struct{}

func (raftLogger) Debug(v ...interface{}) { debugLog("raft: %s", fmt.Sprint(v...)) }
func (raftLogger) Debugf(format string, v ...interface{}) {
	debugLog("raft: "+format, v...)
}
func (raftLogger) Info(v ...interface{}) { logInfo("raft: %s", fmt.Sprint(v...)) }
func (raftLogger) Infof(format string, v ...interface{}) {
	logInfo("raft: "+format, v...)
}
func (raftLogger) Warning(v ...interface{}) { logWarning("raft: %s", fmt.Sprint(v...)) }
func (raftLogger) Warningf(format string, v ...interface{}) {
	logWarning("raft: "+format, v...)
}
func (raftLogger) Error(v ...interface{}) { logError("raft: %s", fmt.Sprint(v...)) }
func (raftLogger) Errorf(format string, v ...interface{}) {
	logError("raft: "+format, v...)
}

// Fatal and Panic keep what the library expects of them: the first ends the
// process and the second panics, which startRaftNode turns into an error.
func (raftLogger) Fatal(v ...interface{}) {
	logMessage("FATAL", "raft: %s", fmt.Sprint(v...))
	os.Exit(1)
}
func (raftLogger) Fatalf(format string, v ...interface{}) {
	logMessage("FATAL", "raft: "+format, v...)
	os.Exit(1)
}
func (raftLogger) Panic(v ...interface{}) {
	msg := fmt.Sprint(v...)
	logMessage("PANIC", "raft: %s", msg)
	panic(msg)
}
func (raftLogger) Panicf(format string, v ...interface{}) {
	msg := fmt.Sprintf(format, v...)
	logMessage("PANIC", "raft: %s", msg)
	panic(msg)
}

// NewPersistentStorage opens the node's raft storage in dataDir, migrating a
// JSON state file left by an earlier version, and recovers its contents.
//
// Only the absence of any state means a fresh start.  State that exists but
// cannot be read holds the term and vote this node has already given out,
// and starting without them would let it vote twice in the same term, so it
// is an error.
func NewPersistentStorage(nodeID uint64, dataDir string) (*PersistentStorage, error) {
	ps := &PersistentStorage{
		MemoryStorage: raft.NewMemoryStorage(),
		dataDir:       dataDir,
		nodeID:        nodeID,
	}

	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %v", err)
	}

	if err := ps.open(); err != nil {
		return nil, fmt.Errorf("cannot load raft state from %s: %v", ps.walPath(), err)
	}
	return ps, nil
}

// getStatePath returns the path to the state file
func (ps *PersistentStorage) getStatePath() string {
	return filepath.Join(ps.dataDir, fmt.Sprintf("node_%d_state.json", ps.nodeID))
}

// loadLegacyJSON loads the JSON state file written by earlier versions into
// the in-memory storage.  It returns nil if there is no such file.
func (ps *PersistentStorage) loadLegacyJSON() error {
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

// Raft write-ahead log.
//
// The raft state lives in one append-only file, node_<id>.wal.  It used to
// be a JSON file that was rewritten in full, with fsync, on every append and
// every HardState change, so every write cost as much as the whole log.  Now
// a Ready appends just its own records and syncs once.
//
// Each record is
//
//	length (4 bytes) | CRC-32C (4 bytes) | type (1 byte) | payload
//
// where length counts the type byte and the payload, and the CRC covers the
// same bytes.  Record types:
//
//	walHardState  a raftpb.HardState
//	walEntry      one raftpb.Entry
//	walSnapshot   the log's base (index and term of the entry just before
//	              the first one held) followed by a raftpb.Snapshot
//
// Replaying the records in order into an empty MemoryStorage rebuilds it:
// entries overwrite conflicting ones exactly as Append does, and a snapshot
// record discards everything before it.  When a snapshot is taken, the file is
// rewritten as a checkpoint - one snapshot record, the remaining entries and
// the HardState, followed by what was saved while that was being written -
// into a temporary file that is synced and renamed over the old one, so the
// file stays bounded and a crash leaves either the old or the new one.  See
// checkpoint().
//
// On startup a damaged record is a hard error, except at the very end of the
// file: a record that runs past the end, or a final record whose CRC does
// not match, is what a crash in the middle of an append leaves behind, and
// it is cut off.  Nothing after it was ever acknowledged.
const (
	walHardState byte = 1
	walEntry     byte = 2
	walSnapshot  byte = 3

	walHeaderSize = 8
)

// walMaxRecordSize is the longest record, type byte included.  It has to
// admit a snapshot of the whole store, which the store keeps below 2 GiB by
// a margin (PGRAFT_KV_IMAGE_BYTES_MAX in pgraft_kv.c) that is far larger than
// what the record adds to it.  A longer record is neither written nor read:
// the limit is checked before anything reaches the disk, because a log that
// cannot be read back is as good as lost.  Tests lower it.
var walMaxRecordSize = maxRaftMessageBytes

// checkWALRecordSize refuses a record with length bytes after its header if
// readWAL would not take it back.
func checkWALRecordSize(length int) error {
	if length > walMaxRecordSize {
		return fmt.Errorf("a record of %d bytes is longer than the raft log can hold (%d)",
			length, walMaxRecordSize)
	}
	return nil
}

var walCRCTable = crc32.MakeTable(crc32.Castagnoli)

func (ps *PersistentStorage) walPath() string {
	return filepath.Join(ps.dataDir, fmt.Sprintf("node_%d.wal", ps.nodeID))
}

// appendWALRecord appends one encoded record to buf.
func appendWALRecord(buf []byte, typ byte, payload []byte) []byte {
	var hdr [walHeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(1+len(payload)))
	crc := crc32.Update(0, walCRCTable, []byte{typ})
	crc = crc32.Update(crc, walCRCTable, payload)
	binary.BigEndian.PutUint32(hdr[4:8], crc)
	buf = append(buf, hdr[:]...)
	buf = append(buf, typ)
	return append(buf, payload...)
}

func walHardStateRecord(buf []byte, hs raftpb.HardState) ([]byte, error) {
	data, err := hs.Marshal()
	if err != nil {
		return nil, err
	}
	return appendWALRecord(buf, walHardState, data), nil
}

func walEntryRecords(buf []byte, entries []raftpb.Entry) ([]byte, error) {
	const payloadOffset = walHeaderSize + 1
	size := 0
	for i := range entries {
		n := entries[i].Size()
		if err := checkWALRecordSize(1 + n); err != nil {
			return nil, fmt.Errorf("entry %d: %w", entries[i].Index, err)
		}
		size += payloadOffset + n
	}
	buf = slices.Grow(buf, size)
	for i := range entries {
		end := len(buf) + payloadOffset + entries[i].Size()
		record := buf[len(buf):end]
		// Marshal directly into the final record instead of allocating and copying a payload.
		if _, err := entries[i].MarshalToSizedBuffer(record[payloadOffset:]); err != nil {
			return nil, err
		}
		record[walHeaderSize] = walEntry
		binary.BigEndian.PutUint32(record[0:4], uint32(len(record)-walHeaderSize))
		binary.BigEndian.PutUint32(record[4:8], crc32.Checksum(record[walHeaderSize:], walCRCTable))
		buf = buf[:end]
	}
	return buf, nil
}

func walSnapshotRecord(buf []byte, baseIndex, baseTerm uint64, snap raftpb.Snapshot) ([]byte, error) {
	if err := checkWALSnapshotSize(snap); err != nil {
		return nil, err
	}
	data, err := snap.Marshal()
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 16, 16+len(data))
	binary.BigEndian.PutUint64(payload[0:8], baseIndex)
	binary.BigEndian.PutUint64(payload[8:16], baseTerm)
	return appendWALRecord(buf, walSnapshot, append(payload, data...)), nil
}

// checkWALSnapshotSize refuses a snapshot whose record would be too long.
func checkWALSnapshotSize(snap raftpb.Snapshot) error {
	if err := checkWALRecordSize(1 + 16 + snap.Size()); err != nil {
		return fmt.Errorf("snapshot at index %d: %w", snap.Metadata.Index, err)
	}
	return nil
}

// walRecord is one record read back from the log.
type walRecord struct {
	typ     byte
	payload []byte
}

// findWALRecord looks for a valid record that starts at offset from or later,
// and returns its offset, or -1 if there is none.  The checksum is computed
// only where the length and the type make sense.  Data that is made to look
// like records could still make that expensive, so the bytes checked are
// limited to a multiple of the data searched; an error is returned beyond
// that.
func findWALRecord(data []byte, from int) (int, error) {
	budget := 16*(len(data)-from) + 1<<20
	for off := from; off+walHeaderSize < len(data); off++ {
		typ := data[off+walHeaderSize]
		if typ != walHardState && typ != walEntry && typ != walSnapshot {
			continue
		}
		length := int(binary.BigEndian.Uint32(data[off : off+4]))
		if length == 0 || length > walMaxRecordSize ||
			length > len(data)-off-walHeaderSize {
			continue
		}
		if budget -= length; budget < 0 {
			return -1, errors.New("cannot tell whether valid records follow")
		}
		body := data[off+walHeaderSize : off+walHeaderSize+length]
		if crc32.Checksum(body, walCRCTable) == binary.BigEndian.Uint32(data[off+4:off+8]) {
			return off, nil
		}
	}
	return -1, nil
}

// checkTornTail returns an error unless what starts at offset off can be a
// record that a crash left incomplete, and so be cut off.  Nothing can have
// been written after such a record.  If a valid one follows, the record is
// damaged instead, and cutting it off would drop entries that this node has
// acknowledged.
func checkTornTail(data []byte, off int) error {
	next, err := findWALRecord(data, off+1)
	if err != nil {
		return err
	}
	if next >= 0 {
		return fmt.Errorf("a valid record follows at offset %d", next)
	}
	return nil
}

// readWAL splits the contents of a log file into records.  It returns the
// records and the length of the valid prefix; if that is shorter than data,
// the rest is a torn final record that the caller must cut off.  A damaged
// record anywhere else is an error.
func readWAL(data []byte) ([]walRecord, int64, error) {
	var records []walRecord
	off := 0
	for off < len(data) {
		rest := len(data) - off
		if rest < walHeaderSize {
			return records, int64(off), nil // torn header
		}
		length := int(binary.BigEndian.Uint32(data[off : off+4]))
		crc := binary.BigEndian.Uint32(data[off+4 : off+8])

		if length == 0 {
			if allZero(data[off:]) {
				return records, int64(off), nil // zero-filled tail
			}
			return nil, 0, fmt.Errorf("invalid record length 0 at offset %d", off)
		}
		if walHeaderSize+length > rest {
			// Torn, or a damaged length.
			if err := checkTornTail(data, off); err != nil {
				return nil, 0, fmt.Errorf("invalid record length %d at offset %d, "+
					"past the end of the file: %w", length, off, err)
			}
			return records, int64(off), nil
		}
		if length > walMaxRecordSize {
			return nil, 0, fmt.Errorf("invalid record length %d at offset %d", length, off)
		}

		body := data[off+walHeaderSize : off+walHeaderSize+length]
		if crc32.Checksum(body, walCRCTable) != crc {
			if off+walHeaderSize+length < len(data) {
				return nil, 0, fmt.Errorf("checksum mismatch in record at offset %d", off)
			}
			// The final record, unless its length is damaged.
			if err := checkTornTail(data, off); err != nil {
				return nil, 0, fmt.Errorf("checksum mismatch in record at offset %d: %w", off, err)
			}
			return records, int64(off), nil
		}

		records = append(records, walRecord{typ: body[0], payload: body[1:]})
		off += walHeaderSize + length
	}
	return records, int64(off), nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// replayWAL rebuilds a MemoryStorage from log records.
func replayWAL(ms *raft.MemoryStorage, records []walRecord) error {
	var pending *raftpb.Snapshot // snapshot taken above the log's base

	for i, rec := range records {
		switch rec.typ {
		case walHardState:
			var hs raftpb.HardState
			if err := hs.Unmarshal(rec.payload); err != nil {
				return fmt.Errorf("record %d: bad HardState: %v", i, err)
			}
			if err := ms.SetHardState(hs); err != nil {
				return fmt.Errorf("record %d: %v", i, err)
			}

		case walEntry:
			var e raftpb.Entry
			if err := e.Unmarshal(rec.payload); err != nil {
				return fmt.Errorf("record %d: bad entry: %v", i, err)
			}
			last, _ := ms.LastIndex()
			if e.Index > last+1 {
				return fmt.Errorf("record %d: entry %d leaves a gap after %d", i, e.Index, last)
			}
			if err := ms.Append([]raftpb.Entry{e}); err != nil {
				return fmt.Errorf("record %d: %v", i, err)
			}

		case walSnapshot:
			if len(rec.payload) < 16 {
				return fmt.Errorf("record %d: short snapshot record", i)
			}
			baseIndex := binary.BigEndian.Uint64(rec.payload[0:8])
			baseTerm := binary.BigEndian.Uint64(rec.payload[8:16])
			var snap raftpb.Snapshot
			if err := snap.Unmarshal(rec.payload[16:]); err != nil {
				return fmt.Errorf("record %d: bad snapshot: %v", i, err)
			}

			// Reset the log to start after the base.  When the snapshot is
			// at the base it is the base; otherwise the base carries the
			// snapshot's configuration, and the snapshot itself is restored
			// once the entries up to it have been replayed.
			pending = nil
			start := raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{
				Index: baseIndex, Term: baseTerm, ConfState: snap.Metadata.ConfState,
			}}
			if !raft.IsEmptySnap(snap) {
				if snap.Metadata.Index == baseIndex {
					start = snap
				} else if snap.Metadata.Index > baseIndex {
					pending = &snap
				}
			}
			if baseIndex > 0 {
				if err := ms.ApplySnapshot(start); err != nil && err != raft.ErrSnapOutOfDate {
					return fmt.Errorf("record %d: %v", i, err)
				}
			}

		default:
			return fmt.Errorf("record %d: unknown type %d", i, rec.typ)
		}
	}

	if pending != nil {
		cs := pending.Metadata.ConfState
		if _, err := ms.CreateSnapshot(pending.Metadata.Index, &cs, pending.Data); err != nil &&
			err != raft.ErrSnapOutOfDate {
			return fmt.Errorf("cannot restore snapshot at index %d: %v", pending.Metadata.Index, err)
		}
	}

	// The commit index may not point past the log we actually hold.
	hs, _, _ := ms.InitialState()
	last, _ := ms.LastIndex()
	if hs.Commit > last {
		logWarning("HardState.Commit (%d) exceeds the last log index (%d), clamping", hs.Commit, last)
		hs.Commit = last
		if err := ms.SetHardState(hs); err != nil {
			return err
		}
	}
	return nil
}

// open recovers the storage from the log, migrating a JSON state file first
// if that is all there is, and opens the log for appending.
func (ps *PersistentStorage) open() error {
	path := ps.walPath()
	legacy := ps.getStatePath()

	// A crash can leave an unfinished checkpoint, which may be large.
	if err := os.Remove(path + ".tmp"); err != nil && !os.IsNotExist(err) {
		return err
	}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		records, valid, err := readWAL(data)
		if err != nil {
			return err
		}
		if valid < int64(len(data)) {
			logWarning("discarding %d bytes of a torn record at the end of %s",
				int64(len(data))-valid, path)
			if err := os.Truncate(path, valid); err != nil {
				return fmt.Errorf("cannot truncate torn record: %v", err)
			}
		}
		if err := replayWAL(ps.MemoryStorage, records); err != nil {
			return err
		}
		// A migration that wrote the log but stopped before renaming the
		// old file leaves it behind; the log is authoritative.
		if _, err := os.Stat(legacy); err == nil {
			if err := retireLegacyState(legacy, ps.dataDir); err != nil {
				return err
			}
		}

	case os.IsNotExist(err):
		if _, err := os.Stat(legacy); err == nil {
			// Upgrade from the JSON state file, once.
			if err := ps.loadLegacyJSON(); err != nil {
				return fmt.Errorf("cannot migrate %s: %v", legacy, err)
			}
			if _, err := ps.checkpoint(context.Background(), nil, 0); err != nil {
				return fmt.Errorf("cannot migrate %s: %v", legacy, err)
			}
			if err := retireLegacyState(legacy, ps.dataDir); err != nil {
				return err
			}
			logInfo("migrated raft state from %s to %s", legacy, path)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("failed to stat state file: %v", err)
		} else {
			logInfo("no existing raft state for node %d", ps.nodeID)
		}

	default:
		return err
	}

	if ps.wal == nil {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		ps.wal, ps.size = f, st.Size()
		if err := syncDir(ps.dataDir); err != nil {
			return err
		}
	}
	return nil
}

// retireLegacyState renames a migrated JSON state file out of the way, so it
// is neither read again nor lost.
func retireLegacyState(legacy, dir string) error {
	if err := os.Rename(legacy, legacy+".migrated"); err != nil {
		return fmt.Errorf("cannot rename %s after migration: %v", legacy, err)
	}
	return syncDir(dir)
}

// writeWAL appends encoded records and syncs them.  If the write fails, the
// file is cut back to where it was, so that a retry does not leave a damaged
// record in the middle of the log.  A failed fsync cannot be retried safely
// (the kernel may have dropped the dirty pages), so it makes the storage
// unusable until the process restarts and replays what is really on disk.
func (ps *PersistentStorage) writeWAL(buf []byte) error {
	if ps.broken != nil {
		return ps.broken
	}
	if ps.wal == nil {
		return errLogClosed
	}
	if len(buf) == 0 {
		return nil
	}

	if _, err := ps.wal.Write(buf); err != nil {
		if terr := ps.wal.Truncate(ps.size); terr != nil {
			ps.broken = fmt.Errorf("raft log is damaged and must be recovered by a restart: "+
				"write failed (%v) and could not be undone (%v)", err, terr)
		}
		recordPersistenceFailure(err)
		return err
	}
	if err := ps.wal.Sync(); err != nil {
		ps.broken = fmt.Errorf("raft log could not be synced and must be recovered by a restart: %v", err)
		recordPersistenceFailure(err)
		return ps.broken
	}
	ps.size += int64(len(buf))
	persistenceSucceeded()
	return nil
}

// SaveReady makes the snapshot, entries and HardState of a Ready durable
// with a single write and a single sync, and then installs them in memory.
// It can be called again for the same Ready after a failure.
func (ps *PersistentStorage) SaveReady(snap raftpb.Snapshot, entries []raftpb.Entry, hs raftpb.HardState) error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	var buf []byte
	var err error
	if !raft.IsEmptySnap(snap) {
		if buf, err = walSnapshotRecord(buf, snap.Metadata.Index, snap.Metadata.Term, snap); err != nil {
			return err
		}
	}
	if buf, err = walEntryRecords(buf, entries); err != nil {
		return err
	}
	if !raft.IsEmptyHardState(hs) {
		if buf, err = walHardStateRecord(buf, hs); err != nil {
			return err
		}
	}
	if err := ps.writeWAL(buf); err != nil {
		return fmt.Errorf("failed to persist raft state: %w", err)
	}

	// ErrSnapOutOfDate means memory already holds this snapshot or a newer
	// one, which is the case when this is a retry.
	if !raft.IsEmptySnap(snap) {
		if err := ps.MemoryStorage.ApplySnapshot(snap); err != nil && err != raft.ErrSnapOutOfDate {
			return err
		}
		ps.received++
	}
	if len(entries) > 0 {
		if err := ps.MemoryStorage.Append(entries); err != nil {
			return err
		}
	}
	if !raft.IsEmptyHardState(hs) {
		if err := ps.MemoryStorage.SetHardState(hs); err != nil {
			return err
		}
	}
	return nil
}

// SetHardState persists the HardState and then installs it in memory.
func (ps *PersistentStorage) SetHardState(hs raftpb.HardState) error {
	return ps.SaveReady(raftpb.Snapshot{}, nil, hs)
}

// Append persists entries and then installs them in memory.
func (ps *PersistentStorage) Append(entries []raftpb.Entry) error {
	return ps.SaveReady(raftpb.Snapshot{}, entries, raftpb.HardState{})
}

// ApplySnapshot persists a snapshot received from the leader and then
// installs it in memory.
func (ps *PersistentStorage) ApplySnapshot(snapshot raftpb.Snapshot) error {
	return ps.SaveReady(snapshot, nil, raftpb.HardState{})
}

// CreateSnapshot takes a snapshot without compacting the log.  It and Compact
// stand in front of the methods of MemoryStorage, which would change nothing
// on disk.
func (ps *PersistentStorage) CreateSnapshot(i uint64, cs *raftpb.ConfState, data []byte) (raftpb.Snapshot, error) {
	return ps.checkpoint(context.Background(), &raftpb.Snapshot{Data: data,
		Metadata: raftpb.SnapshotMetadata{Index: i, ConfState: *cs}}, 0)
}

// Compact discards the log up to compactIndex.
func (ps *PersistentStorage) Compact(compactIndex uint64) error {
	if first, err := ps.FirstIndex(); err != nil {
		return err
	} else if compactIndex < first {
		return raft.ErrCompacted
	}
	_, err := ps.checkpoint(context.Background(), nil, compactIndex)
	return err
}

const (
	// checkpointSyncBytes is how much of a checkpoint is written between two
	// syncs.  Left to one sync at the end, the file system would have the
	// whole store to write at once, and a sync of the log would wait for it.
	checkpointSyncBytes = 8 << 20

	// checkpointWriteBytes is how much is written between two looks at
	// whether the checkpoint is still wanted.
	checkpointWriteBytes = 1 << 20

	// checkpointTailBytes is how much of the log may be left to copy while
	// writers wait, and checkpointTailRounds how often a checkpoint tries to
	// get below that before it lets them wait for more.
	checkpointTailBytes  = 64 << 10
	checkpointTailRounds = 10
)

// checkpointIO holds the steps of a checkpoint that can fail.  Tests replace
// them.
var checkpointIO = struct {
	write   func(f *os.File, p []byte) (int, error)
	sync    func(f *os.File) error
	rename  func(from, to string) error
	syncDir func(dir string) error
}{(*os.File).Write, (*os.File).Sync, os.Rename, syncDir}

// checkpointWriter writes the file of a checkpoint in pieces, until ctx ends.
type checkpointWriter struct {
	ctx      context.Context
	file     *os.File
	size     int64
	unsynced int
}

func (w *checkpointWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if err := w.ctx.Err(); err != nil {
			return written, err
		}
		n, err := checkpointIO.write(w.file, p[:min(len(p), checkpointWriteBytes)])
		written += n
		w.size += int64(n)
		w.unsynced += n
		if err != nil {
			return written, err
		}
		p = p[n:]
		if w.unsynced >= checkpointSyncBytes {
			if err := w.sync(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *checkpointWriter) sync() error {
	w.unsynced = 0
	return checkpointIO.sync(w.file)
}

// checkpointState is what a checkpoint starts with: the state of the storage
// at one moment, with the new snapshot in it and without what is compacted.
type checkpointState struct {
	baseIndex uint64
	baseTerm  uint64
	snap      raftpb.Snapshot
	entries   []raftpb.Entry
	hs        raftpb.HardState
}

// checkpointStateLocked collects the state.  It copies neither the snapshot
// nor the entries: MemoryStorage never changes either in place.
func (ps *PersistentStorage) checkpointStateLocked(snap *raftpb.Snapshot, compactTo uint64) (checkpointState, error) {
	var c checkpointState
	ms := ps.MemoryStorage

	first, err := ms.FirstIndex()
	if err != nil {
		return c, err
	}
	last, err := ms.LastIndex()
	if err != nil {
		return c, err
	}
	if c.snap, err = ms.Snapshot(); err != nil {
		return c, err
	}
	if snap != nil {
		if snap.Metadata.Index <= c.snap.Metadata.Index {
			return c, raft.ErrSnapOutOfDate
		}
		c.snap = *snap
		if c.snap.Metadata.Term, err = ms.Term(snap.Metadata.Index); err != nil {
			return c, err
		}
	}
	if err := checkWALSnapshotSize(c.snap); err != nil {
		return c, err
	}

	// The log always reaches back to the snapshot.
	c.baseIndex = max(first-1, min(compactTo, c.snap.Metadata.Index))
	if c.baseTerm, err = ms.Term(c.baseIndex); err != nil {
		return c, err
	}
	if last > c.baseIndex {
		// maxSize must be unbounded, or Entries returns a single entry.
		if c.entries, err = ms.Entries(c.baseIndex+1, last+1, math.MaxUint64); err != nil {
			return c, err
		}
	}
	c.hs, _, err = ms.InitialState()
	return c, err
}

// write writes the records of the state.
func (c *checkpointState) write(w io.Writer) error {
	if err := writeWALSnapshot(w, c.baseIndex, c.baseTerm, c.snap); err != nil {
		return err
	}
	var buf []byte
	for entries := c.entries; len(entries) > 0; {
		n, size := 0, 0
		for n < len(entries) && size < checkpointWriteBytes {
			size += entries[n].Size()
			n++
		}
		var err error
		if buf, err = walEntryRecords(buf[:0], entries[:n]); err != nil {
			return err
		}
		if _, err := w.Write(buf); err != nil {
			return err
		}
		entries = entries[n:]
	}
	if raft.IsEmptyHardState(c.hs) {
		return nil
	}
	buf, err := walHardStateRecord(nil, c.hs)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// writeWALSnapshot writes the record that walSnapshotRecord returns, without
// a copy of the snapshot's data, which can be most of the memory there is.
func writeWALSnapshot(w io.Writer, baseIndex, baseTerm uint64, snap raftpb.Snapshot) error {
	if err := checkWALSnapshotSize(snap); err != nil {
		return err
	}
	data := snap.Data
	snap.Data = nil
	metadata, err := snap.Marshal()
	if err != nil {
		return err
	}

	start := []byte{walSnapshot}
	start = binary.BigEndian.AppendUint64(start, baseIndex)
	start = binary.BigEndian.AppendUint64(start, baseTerm)
	if data != nil {
		start = append(start, 1<<3|2) // field 1 of raftpb.Snapshot, bytes
		start = binary.AppendUvarint(start, uint64(len(data)))
	}

	var crc uint32
	length := 0
	for _, part := range [][]byte{start, data, metadata} {
		crc = crc32.Update(crc, walCRCTable, part)
		length += len(part)
	}
	header := binary.BigEndian.AppendUint32(nil, uint32(length))
	header = binary.BigEndian.AppendUint32(header, crc)
	for _, part := range [][]byte{header, start, data, metadata} {
		if _, err := w.Write(part); err != nil {
			return err
		}
	}
	return nil
}

// checkpoint takes a snapshot, unless snap is nil, and discards the log up to
// compactTo, though never beyond the snapshot, by replacing the log file with
// a shorter one.  It returns the snapshot the storage then has.  The term in
// snap is filled in here.
//
// The file holds the whole store and can take seconds to write.  SaveReady
// must not wait for that, since without it raft can do nothing, so it goes on
// appending to the old file meanwhile:
//
//  1. With mu held, note the state in memory and the length of the file.
//     SaveReady changes both under mu, so the state is what the file up to
//     that length says.
//  2. Without mu, write the state to a temporary file and sync it.
//  3. Copy what has been appended to the old file since.  The records can be
//     copied as they are: replayed after the state they lead to the same
//     result as in the old file.  Only complete, synced records lie within
//     ps.size.  Repeat this until little is left.
//  4. With mu held, copy and sync the rest, rename the file over the old one,
//     sync the directory, append to the new file from now on, and make the
//     same change in memory.
//
// Raft is told that something is saved only when SaveReady has returned, and
// then it is in the old file.  That is the log until the rename, and nothing
// is added to it between the copy of the rest and the rename, so both files
// hold everything acknowledged at the moment one replaces the other.  A crash
// or an error before the rename leaves the old file, and no change in memory.
// If the directory cannot be synced it is not known which of the two a crash
// would leave.  Both are complete then, but would not be after another write,
// so none is accepted.
//
// A snapshot received from the leader makes the one being taken obsolete.
// SaveReady has then stored it in the old file, which stays.
func (ps *PersistentStorage) checkpoint(ctx context.Context, snap *raftpb.Snapshot, compactTo uint64) (raftpb.Snapshot, error) {
	ps.checkpointMu.Lock()
	defer ps.checkpointMu.Unlock()

	result, err := ps.writeCheckpoint(ctx, snap, compactTo)
	if err != nil && ctx.Err() == nil && err != raft.ErrSnapOutOfDate {
		recordPersistenceFailure(err)
	}
	return result, err
}

func (ps *PersistentStorage) writeCheckpoint(ctx context.Context, snap *raftpb.Snapshot, compactTo uint64) (raftpb.Snapshot, error) {
	var none raftpb.Snapshot
	path := ps.walPath()
	tmp := path + ".tmp"

	// Step 1.  There is no old file yet when a node is migrated.
	ps.mu.Lock()
	state, old, err := ps.startCheckpointLocked(snap, compactTo)
	copied, received := ps.size, ps.received
	ps.mu.Unlock()
	if old != nil {
		defer old.Close()
	}
	if err != nil {
		return none, err
	}

	// Step 2.
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return none, err
	}
	renamed := false
	defer func() {
		if !renamed {
			file.Close()
			os.Remove(tmp)
		}
	}()
	w := &checkpointWriter{ctx: ctx, file: file}
	if err := state.write(w); err != nil {
		return none, err
	}
	if err := w.sync(); err != nil {
		return none, err
	}

	// Step 3.
	copyUpTo := func(end int64) error {
		if old == nil || end == copied {
			return nil
		}
		n, err := io.Copy(w, io.NewSectionReader(old, copied, end-copied))
		if err != nil {
			return err
		}
		if n != end-copied {
			return errors.New("the raft log is shorter than it should be")
		}
		copied = end
		return w.sync()
	}
	for i := 0; i < checkpointTailRounds; i++ {
		ps.mu.Lock()
		end := ps.size
		ps.mu.Unlock()
		if end-copied <= checkpointTailBytes {
			break
		}
		if err := copyUpTo(end); err != nil {
			return none, err
		}
	}

	// Step 4.
	ps.mu.Lock()
	defer ps.mu.Unlock()
	switch {
	case ps.broken != nil:
		return none, ps.broken
	case ps.closed:
		return none, errLogClosed
	case ps.received != received:
		return none, raft.ErrSnapOutOfDate
	}
	if err := copyUpTo(ps.size); err != nil {
		return none, err
	}
	if err := checkpointIO.rename(tmp, path); err != nil {
		// Over a network the rename can have been carried out all the same.
		if ps.wal != nil && !sameFile(ps.wal, path) {
			ps.broken = fmt.Errorf("the raft log was replaced and must be recovered by a restart: %v", err)
		}
		return none, err
	}
	renamed = true
	if ps.wal != nil {
		ps.wal.Close()
	}
	ps.wal, ps.size = file, w.size
	if err := checkpointIO.syncDir(ps.dataDir); err != nil {
		ps.broken = fmt.Errorf("raft log directory could not be synced and must be recovered by a restart: %v", err)
		return none, ps.broken
	}

	if snap != nil {
		if _, err := ps.MemoryStorage.CreateSnapshot(snap.Metadata.Index,
			&snap.Metadata.ConfState, snap.Data); err != nil {
			return none, err
		}
	}
	if err := ps.MemoryStorage.Compact(state.baseIndex); err != nil && err != raft.ErrCompacted {
		return none, err
	}
	persistenceSucceeded()
	return state.snap, nil
}

// startCheckpointLocked is step 1 of checkpoint().  It returns the state and
// the log file, open for reading, or nil if there is none.
func (ps *PersistentStorage) startCheckpointLocked(snap *raftpb.Snapshot, compactTo uint64) (checkpointState, *os.File, error) {
	if ps.broken != nil {
		return checkpointState{}, nil, ps.broken
	}
	if ps.closed {
		return checkpointState{}, nil, errLogClosed
	}
	state, err := ps.checkpointStateLocked(snap, compactTo)
	if err != nil || ps.wal == nil {
		return state, nil, err
	}
	old, err := os.Open(ps.walPath())
	return state, old, err
}

// sameFile says whether f is still the file at path.
func sameFile(f *os.File, path string) bool {
	have, err := f.Stat()
	if err != nil {
		return false
	}
	want, err := os.Stat(path)
	return err == nil && os.SameFile(have, want)
}

var errLogClosed = errors.New("raft log is closed")

// Close syncs and closes the log.  A checkpoint that is still being written
// is dropped.
func (ps *PersistentStorage) Close() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.wal == nil {
		return nil
	}
	err := ps.wal.Sync()
	if cerr := ps.wal.Close(); err == nil {
		err = cerr
	}
	ps.wal = nil
	ps.closed = true
	return err
}

// persistenceSucceeded records a successful write.
func persistenceSucceeded() {
	persistenceMutex.Lock()
	lastPersistenceTime = time.Now()
	persistenceMutex.Unlock()

	if n := atomic.SwapInt64(&persistenceFailureCount, 0); n > 0 {
		logInfo("persistence recovered after %d failures", n)
	}
}

// Additional required global variables
var (
	committedIndex      uint64
	appliedIndex        uint64
	lastIndex           uint64
	messagesProcessed   int64
	logEntriesCommitted int64
	heartbeatsSent      int64

	// Node and connection management
	nodes         map[uint64]string
	connMutex     sync.RWMutex
	currentNodeID uint64 // Current node's ID (set during init)

	// Cluster state, guarded by clusterStateMu
	clusterState   ClusterState
	clusterStateMu sync.Mutex

	// The members that pgraft.initial_cluster lists, with their member IDs
	// worked out.  Populated during initialization and never changed.
	initialClusterMembers []clusterMember
	initialClusterMutex   sync.RWMutex

	// Error tracking
	errorCount int64
)

// clusterMember is one member listed in pgraft.initial_cluster.  As parsed,
// id is the ID given in the name:id form, or 0; resolveIdentity() fills in
// the ID of every member.
type clusterMember struct {
	name string
	addr string
	id   uint64
}

// maxClusterSize is the most members a cluster can have, voters and learners
// together.  It matches PGRAFT_MAX_NODES on the C side.
const maxClusterSize = C.PGRAFT_STATS_MAX_PEERS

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
	startupTime time.Time
)

// Error recording function
func recordError(err error) {
	atomic.AddInt64(&errorCount, 1)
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

// debugLog logs at debug level.
func debugLog(format string, args ...interface{}) {
	if logEnabled(logLevelDebug) {
		logMessage("DEBUG", format, args...)
	}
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
		logWarning("already running")
		return 0
	}

	if atomic.LoadInt32(&initialized) == 0 {
		logError("not initialized")
		return -1
	}

	logInfo("INFO - Starting background processing (worker-driven model)")

	// Configure Go runtime
	runtime.GOMAXPROCS(runtime.NumCPU())
	logInfo("Go runtime configured: GOMAXPROCS=%d, NumCPU=%d", runtime.GOMAXPROCS(0), runtime.NumCPU())

	// stopChan and raftCtx are created once, by initialization, and never
	// replaced: they used to be swapped here while goroutines from a
	// previous start were still reading them.  A stopped node cannot be
	// started again, because raft's node cannot; the worker process has to
	// be restarted instead.
	if atomic.LoadInt32(&stopped) == 1 {
		logError("raft has been stopped in this process and cannot be started again")
		return -1
	}

	// Start the goroutines that run for as long as raft does: the single
	// Ready consumer, the single tick source, the receiver that steps
	// incoming messages and the connection monitor.  pgraft_go_stop waits
	// for them.
	node, ctx, stop := raftNode, raftCtx, stopChan
	runGoroutine(func() { raftProcessingLoop() })
	runGoroutine(func() { tickLoop(node, ctx, stop) })
	runGoroutine(func() { messageReceiver() })
	runGoroutine(func() { connectionMonitor() })
	runGoroutine(func() { readIndexes.run(node, ctx, stop, readsRequested, readsServed) })
	runGoroutine(func() { leases.run(ctx, proposeLeaseExpiry) })
	runGoroutine(func() { serveLeaseRequests(ctx) })
	announceTestBuild()
	clientMutex.Lock()
	member := selfDescription(clientConfigured)
	clientMutex.Unlock()
	runGoroutine(func() { announceMember(member, ctx, stop) })

	atomic.StoreInt32(&running, 1)
	logInfo("raft started: Ready processing and ticking every %v", currentRaftTiming().tick)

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
	countProposal(err)
	if err != nil {
		logError("failed to propose to raft: %v", err)
		return -1
	}

	debugLog("successfully proposed entry to raft")
	return 0
}

// pgraft_go_stop shuts raft down for good: it stops the goroutines, closes
// the peer connections, stops raft's node and makes the storage durable.  It
// is idempotent, and cleanup_pgraft calls it when the worker exits.
//
//export pgraft_go_stop
func pgraft_go_stop() C.int {
	if !atomic.CompareAndSwapInt32(&stopped, 0, 1) {
		return 0
	}
	if atomic.LoadInt32(&initialized) == 0 {
		return 0
	}

	// Clients first, while there is still a raft node to answer from.
	stopClientPort()

	// Not under raftMutex: the receiver takes it to step messages, and we
	// are about to wait for the receiver to exit.
	atomic.StoreInt32(&running, 0)
	close(stopChan)
	raftCancel()

	// Close all connections, which also ends the readers blocked on them.
	connMutex.Lock()
	for nodeID, managedConn := range connections {
		managedConn.Conn.Close()
		delete(connections, nodeID)
	}
	connMutex.Unlock()

	done := make(chan struct{})
	go func() {
		raftGoroutines.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopTimeout):
		logWarning("raft goroutines did not stop within %v", stopTimeout)
	}

	raftNode.Stop()

	if err := raftStorage.Close(); err != nil {
		logError("failed to close persistent storage: %v", err)
	}

	logInfo("raft stopped")
	return 0
}

// stopTimeout bounds how long pgraft_go_stop waits for the goroutines.
const stopTimeout = 3 * time.Second

// raftGoroutines tracks the long-running goroutines started by
// pgraft_go_start, so that pgraft_go_stop can wait for them.
var raftGoroutines sync.WaitGroup

// stopped is set once pgraft_go_stop has run.
var stopped int32

func runGoroutine(f func()) {
	raftGoroutines.Add(1)
	go func() {
		defer raftGoroutines.Done()
		f()
	}()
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

	conf := getConfState()
	ids := sortedMembers(conf)
	if len(ids) == 0 {
		for _, member := range initial {
			ids = append(ids, member.id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	if len(ids) == 0 {
		return C.CString("[]")
	}

	// Work out which nodes are active.  A node missing from activeNodes is one
	// this node has no way of observing, and is reported as unknown (null).
	var activeNodes map[uint64]bool
	var progress map[uint64]tracker.Progress
	var isLeader bool
	if node, ok := liveNode(); ok {
		status := node.Status()
		activeNodes = make(map[uint64]bool)
		isLeader = (status.RaftState == raft.StateLeader)
		progress = status.Progress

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

	// Keep the same field order as the previous JSON map encoding.  Match is
	// the highest log index the member is known to hold, which only the
	// leader tracks; elsewhere it is null.
	type memberJSON struct {
		Active  *bool   `json:"active"`
		Address string  `json:"address"`
		ID      uint64  `json:"id"`
		Match   *uint64 `json:"match"`
		Name    string  `json:"name"`
		Role    string  `json:"role"`
	}
	nodesList := make([]memberJSON, len(ids))
	nodesMutex.RLock()
	for i, id := range ids {
		// Members from initial_cluster have the name given there; members
		// added later are known by ID and address only.
		nodesList[i] = memberJSON{Address: nodes[id], ID: id, Name: memberName(initial, id, nodes[id]),
			Role: confStateRole(conf, id)}
		if pr, ok := progress[id]; ok && isLeader {
			match := pr.Match
			nodesList[i].Match = &match
		}
		// nil is marshalled as JSON null. A leader reports a member it
		// cannot observe as inactive.
		if active, known := activeNodes[id]; known || isLeader {
			nodesList[i].Active = &active
		}
	}
	nodesMutex.RUnlock()

	jsonData, err := json.Marshal(nodesList)
	if err != nil {
		logError("failed to marshal nodes: %v", err)
		return C.CString("{\"error\": \"failed to marshal nodes\"}")
	}

	return C.CString(string(jsonData))
}

// memberName returns the name pgraft.initial_cluster gives the member with
// this ID, or "".  A node that joined a cluster numbered by position does
// not know the IDs of the members it lists, so the address is tried next.
func memberName(initial []clusterMember, id uint64, addr string) string {
	for _, member := range initial {
		if member.id == id {
			return member.name
		}
	}
	if addr != "" {
		for _, member := range initial {
			if member.addr == addr {
				return member.name
			}
		}
	}
	return ""
}

// memberAddress returns the address pgraft.initial_cluster gives the member
// with this ID, or "".
func memberAddress(initial []clusterMember, id uint64) string {
	for _, member := range initial {
		if member.id == id {
			return member.addr
		}
	}
	return ""
}

// cleanup_pgraft is called by the C side as the background worker exits.
//
//export cleanup_pgraft
func cleanup_pgraft() {
	pgraft_go_stop()
}

// pgraftVersion must match PGRAFT_VERSION in pgraft.c; pgraft_go_check_version()
// compares the two at load time and warns on a mismatch.
const pgraftVersion = "4.0"

//export pgraft_go_version
func pgraft_go_version() *C.char {
	return C.CString(pgraftVersion)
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

	refreshLogLevel()
	raft.SetLogger(raftLogger{})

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
	tickIntervalMs := int(config.tick_interval)
	snapshotInterval := int(config.snapshot_interval)
	memberCount := int(config.cluster_member_count)

	// Extract pre-parsed cluster members from C struct (already split into host/port)
	if memberCount == 0 || config.cluster_members == nil {
		logError("no cluster members provided in configuration")
		return -1
	}

	if memberCount > maxClusterSize {
		logError("pgraft.initial_cluster lists %d members; a cluster can have at most %d",
			memberCount, maxClusterSize)
		return -1
	}

	clusterMembers := make([]clusterMember, 0, memberCount)
	membersSlice := (*[1 << 30]C.struct_pgraft_go_cluster_member)(unsafe.Pointer(config.cluster_members))[:memberCount:memberCount]

	logInfo("==== PARSING CLUSTER MEMBERS: memberCount=%d (max: %d) ====", memberCount, maxClusterSize)
	for i := 0; i < memberCount; i++ {
		memberName := C.GoString(membersSlice[i].name)
		peerHost := C.GoString(membersSlice[i].peer_host)
		peerPort := int(membersSlice[i].peer_port)
		peerAddr := joinHostPort(peerHost, peerPort)

		explicitID := uint64(0)
		if membersSlice[i].member_id > 0 {
			explicitID = uint64(membersSlice[i].member_id)
		}

		clusterMembers = append(clusterMembers, clusterMember{name: memberName, addr: peerAddr, id: explicitID})
		logInfo("cluster member: %s -> %s (host=%s, port=%d)", memberName, peerAddr, peerHost, peerPort)
	}

	// The member IDs, this node's included, are worked out further down,
	// once the data directory is known: see resolveIdentity().

	// clusterID is the cluster token, a secret: it must not reach the log.
	logInfo("initializing node '%s' at %s:%d", nodeName, address, port)
	logInfo("using etcd-style configuration: election_timeout=%dms, heartbeat_interval=%dms, snapshot_interval=%d, data_dir=%s",
		electionTimeout, heartbeatInterval, snapshotInterval, dataDir)

	// snapshot_interval is the number of applied entries between snapshots.
	// It was previously read from the config and then never used, so the log
	// was never compacted at all.
	if snapshotInterval > 0 {
		atomic.StoreUint64(&snapshotThreshold, uint64(snapshotInterval))
	} else {
		atomic.StoreUint64(&snapshotThreshold, defaultSnapshotThreshold)
		logWarning("pgraft.snapshot_count not set, using default snapshot interval of %d entries",
			defaultSnapshotThreshold)
	}

	// Peers authenticate each other with a key derived from the cluster
	// token, so there has to be one.
	if clusterID == "" {
		logError("pgraft.initial_cluster_token must be set: it authenticates the peers")
		return -1
	}
	peerAuthKey = derivePeerAuthKey(clusterID)
	peerListenHost = listenHost

	// The peer_* settings are the etcd names for the same thing and take
	// precedence, so a configuration written for etcd's peer transport
	// works as it stands.
	tlsConfig, err := loadPeerTLS(peerTLSSettings{
		certFile:       firstSet(C.GoString(config.peer_cert_file), C.GoString(config.cert_file)),
		keyFile:        firstSet(C.GoString(config.peer_key_file), C.GoString(config.key_file)),
		clientCertFile: C.GoString(config.client_cert_file),
		clientKeyFile:  C.GoString(config.client_key_file),
		caFile:         firstSet(C.GoString(config.peer_trusted_ca_file), C.GoString(config.trusted_ca_file)),
		clientCertAuth: config.peer_client_cert_auth != 0 || config.client_cert_auth != 0,
	})
	if err != nil {
		logError("cannot set up TLS for the peer transport: %v", err)
		return -1
	}
	peerTLSConfig = tlsConfig
	switch {
	case tlsConfig == nil:
		logInfo("peer transport does not use TLS: raft traffic is not encrypted")
	case tlsConfig.server.ClientAuth == tls.RequireAndVerifyClientCert:
		logInfo("peer transport uses TLS with client certificate authentication")
	default:
		logInfo("peer transport uses TLS")
	}

	clientPort, err := loadClientConfig(clientSettings{
		listenURLs:     C.GoString(config.listen_client_urls),
		advertiseURLs:  C.GoString(config.advertise_client_urls),
		certFile:       C.GoString(config.client_api_cert_file),
		keyFile:        C.GoString(config.client_api_key_file),
		caFile:         C.GoString(config.client_api_trusted_ca_file),
		certAuth:       config.client_api_cert_auth != 0,
		passwordFile:   C.GoString(config.client_api_password_file),
		accessFile:     C.GoString(config.client_api_access_file),
		maxConnections: int(config.client_api_max_connections),
		requestTimeout: time.Duration(config.client_api_request_timeout) * time.Millisecond,
		metrics:        metricsAccess(config.client_api_metrics),
	}, peerAuthKey)
	if err != nil {
		logError("cannot set up the client port: %v", err)
		return -1
	}
	clientConfigured = clientPort

	logInfo("==== LOADED %d cluster members from parsed configuration ====", len(clusterMembers))

	raftMutex.Lock()
	defer raftMutex.Unlock()

	if atomic.LoadInt32(&initialized) == 1 {
		logWarning("node already initialized, skipping")
		return 0 // Already initialized
	}

	// IMPORTANT: Determine Raft ID FIRST before creating storage
	// This ensures persistent storage uses the correct Raft ID

	// There is no fallback directory.  The C side has already refused a
	// directory inside the PostgreSQL data directory.
	if err := checkDataDirPath(dataDir); err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}

	// NOTE: Storage creation moved after Raft ID determination

	// raft counts time in ticks.  The timeouts must be whole numbers of
	// ticks, and raft panics on a combination it does not accept, so check
	// them here, where the error can name the settings.
	if tickIntervalMs <= 0 {
		tickIntervalMs = defaultTickIntervalMs
	}
	timing, err := checkRaftTiming(tickIntervalMs, electionTimeout, heartbeatInterval)
	if err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}
	electionTick, heartbeatTick := timing.electionTick, timing.heartbeatTick
	logInfo("raft timing: electionTick=%d, heartbeatTick=%d (tick interval=%dms)",
		electionTick, heartbeatTick, tickIntervalMs)

	messageChan = make(chan raftpb.Message, 4096)
	stopChan = make(chan struct{})
	reconnectChan = make(chan uint64, 256) // Buffered channel for reconnect requests
	connections = make(map[uint64]*ManagedConnection)
	logInfo("DEBUG - Communication channels initialized")

	// Whether a new cluster starts from a file; see restore.go.
	wantsToJoin := config.initial_cluster_state == 0
	restore := restoreRequest{
		path:   C.GoString(config.restore_file),
		failed: C.GoString(config.restore_error),
		digest: C.GoString(config.restore_digest),
		index:  uint64(config.restore_index),
	}
	restoring, err := checkRestore(dataDir, restore, wantsToJoin,
		config.force_new_cluster != 0, recoverAppliedIndex())
	if err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}
	if restoring {
		restore.image = C.GoBytes(unsafe.Pointer(config.restore_image), C.int(config.restore_image_len))
	}

	// Work out the member IDs, and refuse raft state that belongs to another
	// member or cluster before anything is created in the data directory.
	clusterMembers, thisNodeRaftID, identity, err := resolveIdentity(dataDir, clusterID, nodeName, clusterMembers)
	if err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}

	initialClusterMutex.Lock()
	initialClusterMembers = clusterMembers
	initialClusterMutex.Unlock()

	nodesMutex.Lock()
	if nodes == nil {
		nodes = make(map[uint64]string)
	}
	for _, member := range clusterMembers {
		nodes[member.id] = member.addr
		logInfo("member %d: %s -> %s", member.id, member.name, member.addr)
	}
	nodesMutex.Unlock()

	// The raft ID is the node ID everywhere: node_id, leader_id and the IDs
	// the SQL functions take are all in the same ID space.
	currentNodeID = thisNodeRaftID
	nodeID = int(thisNodeRaftID)
	logInfo("this node, '%s', is member %d", nodeName, thisNodeRaftID)

	// The record is written before any raft state: state with no record is
	// taken to be from a release that numbered members by position.
	if identity != nil {
		if err := os.MkdirAll(dataDir, 0700); err != nil {
			logError("cannot create the data directory %s: %v", dataDir, err)
			return -1
		}
		if err := recordIdentity(dataDir, identity); err != nil {
			logError("cannot record the node identity in %s: %v", dataDir, err)
			return -1
		}
		if identity.byPosition() {
			logInfo("this cluster numbered its members by their position in "+
				"pgraft.initial_cluster; the %d members listed keep those IDs, which "+
				"are now recorded in %s, and the order of the list no longer matters",
				len(identity.Members), filepath.Join(dataDir, identityFile))
		}
	}

	// NOW create persistent storage using the correct Raft ID
	persistentStorage, err := NewPersistentStorage(thisNodeRaftID, dataDir)
	if err != nil {
		logError("failed to create persistent storage for Raft node %d: %v", thisNodeRaftID, err)
		return -1
	}
	raftStorage = persistentStorage
	logInfo("Persistent storage initialized at %s with Raft ID %d", dataDir, thisNodeRaftID)

	if err := startOrigin(raftStorage, clusterMembers, restore, restoring, wantsToJoin); err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}
	if restoring {
		// The snapshot names the members but not their addresses.
		_, conf, err := raftStorage.InitialState()
		if err == nil {
			err = saveMembers(conf)
		}
		if err != nil {
			logError("cannot save the member addresses: %v", err)
			return -1
		}
	}

	// Check if this is a restart by looking at persistent state
	hardState, confState, err := raftStorage.InitialState()
	isRestart := err == nil && (!raft.IsEmptyHardState(hardState) || len(confState.Voters) > 0)
	readyStats.start(hardState)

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
		checkMemberAddresses(clusterMembers, saved)
		nodesMutex.Lock()
		self, haveSelf := nodes[thisNodeRaftID]
		nodes = saved
		if _, ok := nodes[thisNodeRaftID]; !ok && haveSelf {
			nodes[thisNodeRaftID] = self
		}
		nodesMutex.Unlock()
		logInfo("loaded %d saved member addresses", len(saved))
	}

	// Disaster recovery: with pgraft.force_new_cluster the log is rewritten
	// so that this node is the only member, before raft reads it.
	if err := recoverCluster(raftStorage, thisNodeRaftID, config.force_new_cluster != 0,
		otherMemberAddresses(thisNodeRaftID, clusterMembers)); err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}
	hardState, confState, err = raftStorage.InitialState()
	if err != nil {
		logError("cannot read the raft state: %v", err)
		return -1
	}

	// Determine where the state machine already is, so raft does not redeliver
	// entries we have already applied.
	//
	// Leaving Applied at 0 (as this used to) makes raft redeliver EVERY
	// committed entry in the log on every restart, re-running the whole
	// history against the local state machine. The applied index recorded by
	// the C layer is the authority for how far we actually got.
	startApplied := recoverAppliedIndex()

	// If storage holds a snapshot newer than the key/value store - its
	// kv_store.dat was lost, or is older than a snapshot received from the
	// leader - restore the store from the snapshot before anything is
	// replayed.  The restore goes into the apply queue ahead of every entry
	// raft is about to hand out, so the worker carries it out first, and the
	// node resumes at the snapshot's index.
	snap, err := raftStorage.Snapshot()
	if err != nil {
		logError("cannot read the raft snapshot: %v", err)
		return -1
	}
	snapshotPending := false
	if !raft.IsEmptySnap(snap) {
		snapshotLastIndex = snap.Metadata.Index
		if snap.Metadata.Index > startApplied {
			snapshotPending = true
			if len(snap.Data) == 0 {
				logWarning("the raft snapshot at index %d carries no state machine data "+
					"(it was written by an older release), so the key/value store, at "+
					"index %d, cannot be restored from it", snap.Metadata.Index, startApplied)
			} else if !queueSnapshotRestore(snap, false) {
				logError("cannot queue the restore of the raft snapshot at index %d",
					snap.Metadata.Index)
				return -1
			} else {
				logInfo("restoring the key/value store, at index %d, from the raft "+
					"snapshot at index %d", startApplied, snap.Metadata.Index)
				startApplied = snap.Metadata.Index
			}
		}
	}

	// The store holds everything up to here, whatever is delivered again.
	replayEnd = startApplied
	readyStats.counted = startApplied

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

	// raft starts from the snapshot's configuration, so a configuration
	// change after the snapshot has to be delivered again even though the
	// key/value store is already past it.
	resume, err := resumeIndex(raftStorage, snap.Metadata.Index, startApplied)
	if err != nil {
		logError("cannot start raft: %v", err)
		return -1
	}
	if resume < startApplied {
		logInfo("replaying the raft log from index %d, not %d: it has a configuration "+
			"change that the snapshot at index %d does not cover",
			resume+1, startApplied+1, snap.Metadata.Index)
		startApplied = resume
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
		// A read index is confirmed by a majority each time.  The
		// alternative relies on the leader's lease, and so on clocks.
		ReadOnlyOption: raft.ReadOnlySafe,
	}
	setRaftTimingInForce(timing)
	logInfo("Raft configuration created with ID=%d, Applied=%d", thisNodeRaftID, startApplied)

	// The node stopped after storing a snapshot but before applying it, so
	// the saved member addresses may still be those of the membership it had
	// before.  Bring them in line with the snapshot's, as applying it does.
	if snapshotPending && saved != nil {
		var had raftpb.ConfState
		for id := range saved {
			had.Voters = append(had.Voters, id)
		}
		adoptSnapshotMembership(had, snap.Metadata.ConfState)
	}

	// With pgraft.initial_cluster_state = 'existing' this node is joining a
	// cluster that is already running.  It must not bootstrap a cluster of
	// its own: it starts with empty state and no configuration, and waits
	// for the leader, where pgraft.add_node() has been run for it, to send
	// it the log (or a snapshot) with the configuration in it.
	joining := !isRestart && config.initial_cluster_state == 0

	// A new cluster is bootstrapped with one configuration change per member
	// of initial_cluster, in ID order so every member builds the same log
	// whatever the order of its list, and each carrying the member's address
	// like any later change does.
	var peers []raft.Peer
	if !isRestart && !joining {
		peers = bootstrapPeers(clusterMembers)
	}

	node, err := startRaftNode(raftConfig, isRestart || joining, peers)
	if err != nil {
		logError("cannot start raft node %d: %v", thisNodeRaftID, err)
		return -1
	}
	bootstrapPending = len(peers) > 0
	raftHandle = &nodeHandle{n: node}
	raftNode = raftHandle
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
	logInfo("Node %d initialized successfully with etcd-style configuration", nodeID)

	return 0
}

// resumeIndex returns the index raft is told it has applied, given the index
// of the stored snapshot and the index the key/value store is at.
//
// raft takes its configuration from the snapshot and hands out only entries
// after the index it resumes at.  If a configuration change lies between the
// two, raft has to resume just before the first one, or this node would run
// with a membership that lacks it.  The key/value entries that are handed out
// again are skipped, because the store is already past their index.
//
// The log is never compacted beyond the snapshot, so it holds every entry
// after it.  If it does not, the membership cannot be known, and that is an
// error.
func resumeIndex(st raft.Storage, snapIndex, applied uint64) (uint64, error) {
	if applied <= snapIndex {
		return applied, nil
	}
	entries, err := st.Entries(snapIndex+1, applied+1, math.MaxUint64)
	if err != nil {
		return 0, fmt.Errorf("cannot read the raft log from index %d to %d to look for "+
			"configuration changes: %v", snapIndex+1, applied, err)
	}
	for i := range entries {
		switch entries[i].Type {
		case raftpb.EntryConfChange, raftpb.EntryConfChangeV2:
			return entries[i].Index - 1, nil
		}
	}
	return applied, nil
}

// bootstrapPeers returns the members a new cluster starts with, in ID order.
func bootstrapPeers(members []clusterMember) []raft.Peer {
	peers := make([]raft.Peer, 0, len(members))
	for _, member := range members {
		peers = append(peers, raft.Peer{ID: member.id, Context: []byte(member.addr)})
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].ID < peers[j].ID })
	return peers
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

	return addMember(uint64(nodeID), C.GoString(address), int(port), false)
}

// pgraft_go_add_learner adds a member that receives the log but does not
// vote and is not counted towards the quorum.
//
//export pgraft_go_add_learner
func pgraft_go_add_learner(nodeID C.int, address *C.char, port C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_add_learner: %v", r)
			rc = -1
		}
	}()

	return addMember(uint64(nodeID), C.GoString(address), int(port), true)
}

// joinHostPort makes the peer address of a member.  An IPv6 address is put
// in brackets, whether or not host has them already.
func joinHostPort(host string, port int) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// addMember proposes adding a member as a voter or as a learner and waits
// until the change has been applied.
func addMember(id uint64, host string, port int, learner bool) C.int {
	nodeAddr := joinHostPort(host, port)
	want, changeType := roleVoter, raftpb.ConfChangeAddNode
	if learner {
		want, changeType = roleLearner, raftpb.ConfChangeAddLearnerNode
	}

	node, ok := liveNode()
	if !ok {
		logError("cannot add node %d: raft is not running", id)
		return proposeNotRunning
	}

	// Adding a member that already has the role asked for is not an error,
	// so that a caller that retries after a timeout sees the change it asked
	// for.  A member with the other role is refused: raft would otherwise
	// demote a voter, or promote a learner that may not have caught up.
	switch memberRole(node.Status().Config, id) {
	case want:
		logInfo("node %d is already a %s", id, want)
		return 0
	case "":
	default:
		if learner {
			logError("cannot add node %d as a learner: it is already a voter", id)
		} else {
			logError("cannot add node %d as a voter: it is a learner; "+
				"promote it with pgraft.promote_learner(%d)", id, id)
		}
		return proposeWrongRole
	}

	// Remember the address now so that this node can reach the new member as
	// soon as the change is applied.
	nodesMutex.Lock()
	nodes[id] = nodeAddr
	nodesMutex.Unlock()

	cc := raftpb.ConfChange{
		Type:    changeType,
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

	logInfo("added node %d at %s as a %s", id, nodeAddr, want)
	return 0
}

// learnerPromoteMaxLag is how many entries a learner may be behind the
// leader's log and still be promoted.  A learner that is replicating is
// always a few entries behind while writes are in progress.
const learnerPromoteMaxLag = 16

// learnerCaughtUp says whether a learner with progress pr, as tracked by a
// leader whose log ends at lastIndex, could acknowledge entries at once if
// it were a voter: the leader has heard from it recently, it is being sent
// entries as they arrive, and it holds nearly all of the log.
func learnerCaughtUp(pr tracker.Progress, lastIndex uint64, heardRecently bool) bool {
	if !heardRecently || pr.State != tracker.StateReplicate {
		return false
	}
	return pr.Match+learnerPromoteMaxLag >= lastIndex
}

// pgraft_go_promote_learner turns a learner into a voter.  It refuses while
// the learner has not caught up: a voter that cannot acknowledge anything
// counts towards the quorum all the same.
//
//export pgraft_go_promote_learner
func pgraft_go_promote_learner(nodeID C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_promote_learner: %v", r)
			rc = -1
		}
	}()

	id := uint64(nodeID)

	node, ok := liveNode()
	if !ok {
		logError("cannot promote node %d: raft is not running", id)
		return proposeNotRunning
	}

	status := node.Status()
	switch memberRole(status.Config, id) {
	case roleVoter:
		// As with adding, so that a retry after a timeout succeeds.
		logInfo("node %d is already a voter", id)
		return 0
	case "":
		logError("cannot promote node %d: it is not a member", id)
		return proposeWrongRole
	}

	// Only the leader tracks how far each member has got.
	if status.RaftState != raft.StateLeader {
		logError("cannot promote node %d: this node is not the leader", id)
		return proposeFailed
	}
	lastIndex := status.Progress[status.ID].Match
	pr, tracked := status.Progress[id]
	if !tracked || !learnerCaughtUp(pr, lastIndex, peerHeardRecently(id, time.Now())) {
		logError("cannot promote node %d: it has not caught up "+
			"(holds the log up to index %d of %d, replication state %s)",
			id, pr.Match, lastIndex, pr.State)
		return proposeNotCaughtUp
	}

	nodesMutex.RLock()
	nodeAddr := nodes[id]
	nodesMutex.RUnlock()

	cc := raftpb.ConfChange{
		Type:    raftpb.ConfChangeAddNode,
		NodeID:  id,
		Context: []byte(nodeAddr),
	}
	if err := proposeConfChangeAndWait(node, cc); err != nil {
		logError("cannot promote node %d: %v", id, err)
		return proposeErrorCode(err)
	}

	logInfo("promoted node %d to a voter", id)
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

// Return codes of pgraft_go_transfer_leadership, next to proposeNotRunning
// and proposeStopped.  A positive value is the ID of the new leader.
const (
	transferNotLeader   = -10 // this node is not the leader
	transferNotVoter    = -11 // the target is not a voting member
	transferUnreachable = -12 // the target has not been heard from
	transferNoTarget    = -13 // no follower can take over
	transferFailed      = -14 // the target did not take over
)

var (
	errTransferNotLeader   = errors.New("this node is not the leader")
	errTransferNotVoter    = errors.New("not a voting member")
	errTransferUnreachable = errors.New("not reachable")
	errTransferNoTarget    = errors.New("no reachable voting follower")
	errTransferFailed      = errors.New("leadership was not transferred")
)

// transferPollInterval is how often a transfer in progress is checked.
const transferPollInterval = 20 * time.Millisecond

// transferErrorCode maps an error from transferLeadership to the code
// returned to C.
func transferErrorCode(err error) C.int {
	switch {
	case errors.Is(err, errTransferNotLeader):
		return transferNotLeader
	case errors.Is(err, errTransferNotVoter):
		return transferNotVoter
	case errors.Is(err, errTransferUnreachable):
		return transferUnreachable
	case errors.Is(err, errTransferNoTarget):
		return transferNoTarget
	case errors.Is(err, errStopped):
		return proposeStopped
	default:
		return transferFailed
	}
}

// isVoter says whether id votes in the configuration.  During a joint
// configuration only the incoming voters count: a member on its way out is
// a poor choice of leader.
func isVoter(cfg tracker.Config, id uint64) bool {
	_, ok := cfg.Voters[0][id]
	return ok
}

// checkTransferTarget says whether leadership can be handed to target.
// raft ignores a transfer to a learner or to a node it does not know, and
// gives up on an unreachable one only after an election timeout, during
// which it accepts no proposals; so both are refused here, with the reason.
func checkTransferTarget(st raft.Status, target uint64, heard func(uint64) bool) error {
	if !isVoter(st.Config, target) {
		return errTransferNotVoter
	}
	if target != st.ID && !heard(target) {
		return errTransferUnreachable
	}
	return nil
}

// pickTransferTarget returns the reachable voting follower whose log is the
// most up to date, the one with the lowest ID if several are level.
func pickTransferTarget(st raft.Status, heard func(uint64) bool) (uint64, error) {
	var best, bestMatch uint64

	for id := range st.Config.Voters[0] {
		if id == st.ID || !heard(id) {
			continue
		}
		pr, ok := st.Progress[id]
		if !ok {
			continue
		}
		if best == 0 || pr.Match > bestMatch || (pr.Match == bestMatch && id < best) {
			best, bestMatch = id, pr.Match
		}
	}
	if best == 0 {
		return 0, errTransferNoTarget
	}
	return best, nil
}

// transferLeadership hands leadership to target, or to the most up to date
// follower when target is 0, and waits until the new leader is known here.
// It returns the new leader's ID.  raft brings the target's log up to date
// first and abandons the transfer after an election timeout; limit bounds
// the wait in case neither outcome shows.
func transferLeadership(node raft.Node, target uint64, limit time.Duration) (uint64, error) {
	st := node.Status()
	if st.RaftState != raft.StateLeader {
		return 0, errTransferNotLeader
	}

	now := time.Now()
	heard := func(id uint64) bool { return peerHeardRecently(id, now) }
	if target == 0 {
		picked, err := pickTransferTarget(st, heard)
		if err != nil {
			return 0, err
		}
		target = picked
	} else if err := checkTransferTarget(st, target, heard); err != nil {
		return 0, fmt.Errorf("node %d is %w", target, err)
	}

	// Nothing to do, and raft would ignore the request.
	if target == st.ID {
		return target, nil
	}

	ctx, cancel := context.WithTimeout(raftCtx, proposeTimeout)
	node.TransferLeadership(ctx, st.ID, target)
	cancel()

	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(transferPollInterval)
	defer ticker.Stop()

	for {
		cur := node.Status()
		switch {
		case cur.RaftState != raft.StateLeader && cur.Lead == target:
			return target, nil
		case cur.RaftState == raft.StateLeader && cur.LeadTransferee != target:
			// Still the leader with no transfer pending: raft never
			// started it, or gave up after an election timeout.
			return 0, fmt.Errorf("%w: node %d did not take over within the election timeout",
				errTransferFailed, target)
		case cur.RaftState != raft.StateLeader && cur.Lead != 0:
			return 0, fmt.Errorf("%w: node %d became the leader, not node %d",
				errTransferFailed, cur.Lead, target)
		}

		select {
		case <-ticker.C:
		case <-deadline.C:
			return 0, fmt.Errorf("%w: no outcome for node %d within %v",
				errTransferFailed, target, limit)
		case <-raftCtx.Done():
			return 0, errStopped
		case <-stopChan:
			return 0, errStopped
		}
	}
}

// pgraft_go_transfer_leadership hands leadership to nodeID, or to the most
// up to date follower when nodeID is 0.  It returns the new leader's ID, or
// a negative code (see the transfer* constants).
//
//export pgraft_go_transfer_leadership
func pgraft_go_transfer_leadership(nodeID C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_transfer_leadership: %v", r)
			rc = transferFailed
		}
	}()

	node, ok := liveNode()
	if !ok {
		logError("cannot transfer leadership: raft is not running")
		return proposeNotRunning
	}
	if nodeID < 0 {
		return transferNotVoter
	}

	// raft abandons a transfer after one election timeout; allow as long
	// again for the new leader to be heard from.
	limit := 2*activityWindow() + proposeTimeout
	leader, err := transferLeadership(node, uint64(nodeID), limit)
	if err != nil {
		logError("cannot transfer leadership: %v", err)
		return transferErrorCode(err)
	}

	logInfo("leadership transferred to node %d", leader)
	return C.int(leader)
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

	debugLog("pgraft_go_get_leader called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	// Note: Don't check running flag as SQL functions run in different processes
	// The Go library is already loaded and initialized

	if raftNode == nil {
		debugLog("get_leader - raftNode is nil")
		return -1
	}

	status := raftNode.Status()
	debugLog("get_leader - status.Lead=%d, status.RaftState=%d", status.Lead, status.RaftState)

	// Return the leader ID - if this node is the leader, return its ID, otherwise return status.Lead
	if status.RaftState == raft.StateLeader {
		return C.int64_t(raftConfig.ID)
	}
	return C.int64_t(status.Lead)
}

// pgraft_go_get_term returns the current term, or -1 if raft is not
// initialized.  It returns 64 bits: the term used to be cut down to 32.
//
//export pgraft_go_get_term
func pgraft_go_get_term() (rc C.int64_t) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_get_term: %v", r)
			rc = -1
		}
	}()

	debugLog("pgraft_go_get_term called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	// Note: Don't check running flag as SQL functions run in different processes
	// The Go library is already loaded and initialized

	if raftNode == nil {
		debugLog("get_term - raftNode is nil")
		return -1
	}

	status := raftNode.Status()
	if status.Term > math.MaxInt64 {
		return C.int64_t(math.MaxInt64)
	}
	return C.int64_t(status.Term)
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

	debugLog("pgraft_go_is_leader called")

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 {
		debugLog("is_leader - not running")
		return -1 /* Not ready */
	}

	if raftNode == nil {
		debugLog("is_leader - raftNode is nil")
		return -1 /* Not ready */
	}

	status := raftNode.Status()
	isLeader := status.Lead == status.ID
	debugLog("is_leader - status.ID=%d, status.Lead=%d, isLeader=%v", status.ID, status.Lead, isLeader)

	if isLeader {
		return 1
	}
	return 0
}

// settledTerm returns the term this node leads in once its store, which is at
// position in the log, has applied an entry of that term, and 0 otherwise.
// A new leader's log holds every committed entry, so from then on the store
// reflects everything that was committed under earlier leaders.
func settledTerm(leads bool, term, position uint64, st raft.Storage) uint64 {
	if !leads {
		return 0
	}
	if entryTerm, err := st.Term(position); err != nil || entryTerm != term {
		return 0
	}
	return term
}

// pgraft_go_settled_term returns the term in which this node may announce the
// cluster ID, or 0: see settledTerm().
//
//export pgraft_go_settled_term
func pgraft_go_settled_term() (rc C.int64_t) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_settled_term: %v", r)
			rc = 0
		}
	}()

	raftMutex.RLock()
	defer raftMutex.RUnlock()

	if atomic.LoadInt32(&running) == 0 || raftNode == nil || raftStorage == nil {
		return 0
	}
	status := raftNode.Status()
	return C.int64_t(settledTerm(status.RaftState == raft.StateLeader, status.Term,
		storePosition(), raftStorage))
}

// appendResult receives the result of the entry last proposed through
// pgraft_go_append_start.  Only the background worker, which proposes one
// entry at a time, uses it.
var appendResult chan C.int

// startAppend runs propose in the background and leaves its result for
// pollAppend.
func startAppend(propose func() error) {
	appendResult = runProposal(propose)
}

// runProposal runs propose in the background and returns the channel on which
// its result arrives.
func runProposal(propose func() error) chan C.int {
	result := make(chan C.int, 1)
	go func() {
		if err := propose(); err != nil {
			result <- proposeErrorCode(err)
			return
		}
		result <- 0
	}()
	return result
}

// pollAppend waits for the result for at most the given time, and returns
// proposePending if there is none yet.
func pollAppend(wait time.Duration) C.int {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case rc := <-appendResult:
		return rc
	case <-timer.C:
		return proposePending
	}
}

// pgraft_go_append_start proposes an entry and returns without waiting for
// it, so that the worker can go on publishing this node's state.  It returns
// 0, and pgraft_go_append_poll then tells the outcome, or a negative code if
// the entry was not proposed (see the propose* constants).
//
//export pgraft_go_append_start
func pgraft_go_append_start(data *C.char, length C.int) C.int {
	node, ok := liveNode()
	if !ok {
		return proposeNotRunning
	}

	goData := C.GoBytes(unsafe.Pointer(data), length)

	if err := checkProposalSize(len(goData)); err != nil {
		logError("cannot append log entry: %v", err)
		return proposeTooLarge
	}

	startAppend(func() error {
		if err := proposeAndWait(node, goData); err != nil {
			logError("log entry of %d bytes was not confirmed: %v", len(goData), err)
			return err
		}
		atomic.AddInt64(&logEntriesCommitted, 1)
		return nil
	})
	return 0
}

// pgraft_go_append_poll waits up to waitMs milliseconds for the entry given to
// pgraft_go_append_start to be committed and handed to the apply queue.  It
// returns 0 once it has been, proposePending if there is no outcome yet, and
// a negative code when nothing more is waited for.
//
//export pgraft_go_append_poll
func pgraft_go_append_poll(waitMs C.int) C.int {
	return pollAppend(time.Duration(waitMs) * time.Millisecond)
}

// announceResult receives the result of the entry last proposed through
// pgraft_go_announce_start.  Only the background worker uses it.
var announceResult chan C.int

// startAnnounce proposes data in the background and leaves the result for
// pollAnnounce.
func startAnnounce(node raft.Node, data []byte) {
	announceResult = runProposal(func() error {
		err := proposeAndWait(node, data)
		if err != nil {
			debugLog("announcement was not confirmed: %v", err)
		}
		return err
	})
}

// pollAnnounce returns the result, or proposePending if there is none yet.
func pollAnnounce() C.int {
	select {
	case rc := <-announceResult:
		return rc
	default:
		return proposePending
	}
}

// pgraft_go_announce_start proposes an entry that no session waits for.  Raft
// can keep a proposal waiting for seconds when the leader is lost, so nothing
// here waits, and no lock is held meanwhile.  It returns 0, and
// pgraft_go_announce_poll then tells the outcome, or proposeNotRunning.  The
// next entry may be started once there is an outcome.
//
//export pgraft_go_announce_start
func pgraft_go_announce_start(data *C.char, length C.int) C.int {
	node, ok := liveNode()
	if !ok {
		return proposeNotRunning
	}

	startAnnounce(node, C.GoBytes(unsafe.Pointer(data), length))
	return 0
}

// pgraft_go_announce_poll returns 0 once the entry given to
// pgraft_go_announce_start has been committed and handed to the apply queue,
// proposePending if there is no outcome yet, and a negative code when nothing
// more is waited for.  It does not wait.
//
//export pgraft_go_announce_poll
func pgraft_go_announce_poll() C.int {
	return pollAnnounce()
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
// worker's loop.  Ticks now come from tickLoop, a goroutine of their own.
// The worker still calls this once per loop, after it has processed any
// configuration reload, so pgraft.log_level is picked up here.  It returns 0
// while the internal ticker is running and -1 otherwise.
//
//export pgraft_go_tick
func pgraft_go_tick() C.int {
	refreshLogLevel()
	if atomic.LoadInt32(&running) == 0 {
		return -1
	}
	return 0
}

// raftTiming is raft's clock: how long a tick lasts, and the election timeout
// and heartbeat interval counted in ticks.
type raftTiming struct {
	tick          time.Duration
	electionTick  int
	heartbeatTick int
}

func (t raftTiming) electionTimeout() time.Duration {
	return time.Duration(t.electionTick) * t.tick
}

func (t raftTiming) heartbeatInterval() time.Duration {
	return time.Duration(t.heartbeatTick) * t.tick
}

// minElectionMultiple is how many heartbeat intervals the election timeout
// must span at least.  With fewer, a few delayed heartbeats are enough for a
// follower to start an election against a healthy leader.
const minElectionMultiple = 10

// checkRaftTiming converts the timing settings, all in milliseconds, to
// ticks.  The timeouts must be whole numbers of ticks, since raft counts
// nothing finer, and the election timeout must be at least
// minElectionMultiple heartbeat intervals.
func checkRaftTiming(tickMs, electionMs, heartbeatMs int) (raftTiming, error) {
	if tickMs <= 0 {
		return raftTiming{}, fmt.Errorf("pgraft.tick_interval (%d ms) must be positive", tickMs)
	}
	if heartbeatMs <= 0 || heartbeatMs%tickMs != 0 {
		return raftTiming{}, fmt.Errorf("pgraft.heartbeat_interval (%d ms) must be a multiple of "+
			"pgraft.tick_interval (%d ms)", heartbeatMs, tickMs)
	}
	if electionMs <= 0 || electionMs%tickMs != 0 {
		return raftTiming{}, fmt.Errorf("pgraft.election_timeout (%d ms) must be a multiple of "+
			"pgraft.tick_interval (%d ms)", electionMs, tickMs)
	}
	if electionMs/minElectionMultiple < heartbeatMs {
		return raftTiming{}, fmt.Errorf("pgraft.election_timeout (%d ms) must be at least %d times "+
			"pgraft.heartbeat_interval (%d ms)", electionMs, minElectionMultiple, heartbeatMs)
	}
	return raftTiming{
		tick:          time.Duration(tickMs) * time.Millisecond,
		electionTick:  electionMs / tickMs,
		heartbeatTick: heartbeatMs / tickMs,
	}, nil
}

// The timing in force, and the timing a reload has asked for.  A change is
// requested from the worker's thread and carried out by the Ready loop, which
// is the only goroutine that may replace raft's node.
var (
	raftTimingMu      sync.Mutex
	raftTimingInForce raftTiming
	raftTimingWanted  raftTiming
	raftTimingPending atomic.Bool              // raftTimingWanted is to be applied
	raftTickNanos     atomic.Int64             // the tick in force, for tickLoop
	retimeWake        = make(chan struct{}, 1) // wakes the Ready loop for a change
)

func currentRaftTiming() raftTiming {
	raftTimingMu.Lock()
	defer raftTimingMu.Unlock()
	return raftTimingInForce
}

// setRaftTimingInForce records the timing raft now runs with.  The window in
// which a peer counts as heard from follows the election timeout, and
// tickLoop picks the tick up at its next tick.
func setRaftTimingInForce(t raftTiming) {
	raftTimingMu.Lock()
	raftTimingInForce = t
	raftTimingMu.Unlock()

	setActivityWindow(t.electionTimeout())
	raftTickNanos.Store(int64(t.tick))
}

// requestRaftTiming asks the Ready loop to change to the given timing.  A
// request not yet carried out is replaced.
func requestRaftTiming(t raftTiming) {
	raftTimingMu.Lock()
	raftTimingWanted = t
	raftTimingPending.Store(true)
	raftTimingMu.Unlock()

	select {
	case retimeWake <- struct{}{}:
	default:
	}
}

// settleRaftTiming ends the request for t, unless a newer one has replaced
// it meanwhile.  It returns whether no request is left.
func settleRaftTiming(t raftTiming) bool {
	raftTimingMu.Lock()
	defer raftTimingMu.Unlock()

	if raftTimingWanted == t {
		raftTimingPending.Store(false)
	}
	return !raftTimingPending.Load()
}

// Results of pgraft_go_apply_settings.
const (
	settingsApplied    = 0
	settingsNotRunning = -1 // raft is not running
	settingsRejected   = -2 // the timing settings do not go together
)

// pgraft_go_apply_settings puts the settings that can change on a reload
// into effect: the snapshot count at once, the timing as soon as the Ready
// loop has replaced raft's node (see retimer).  A combination of timing
// settings that checkRaftTiming refuses changes nothing.
//
//export pgraft_go_apply_settings
func pgraft_go_apply_settings(tickMs, electionMs, heartbeatMs, snapshotCount C.int) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_apply_settings: %v", r)
			rc = settingsNotRunning
		}
	}()

	if _, ok := liveNode(); !ok {
		return settingsNotRunning
	}

	timing, err := checkRaftTiming(int(tickMs), int(electionMs), int(heartbeatMs))
	if err != nil {
		logError("timing settings not applied: %v", err)
		return settingsRejected
	}

	if snapshotCount > 0 {
		if old := atomic.SwapUint64(&snapshotThreshold, uint64(snapshotCount)); old != uint64(snapshotCount) {
			logInfo("snapshot count changed from %d to %d entries", old, uint64(snapshotCount))
		}
	}

	if timing != currentRaftTiming() || raftTimingPending.Load() {
		requestRaftTiming(timing)
	}
	return settingsApplied
}

// campaignTransferContext is the Context raft puts in the vote requests of
// a node that was told to take over by the leader.
const campaignTransferContext = "CampaignTransfer"

// nodeHandle is the raft.Node everything else uses.  It forwards to the
// node currently running, which the Ready loop replaces when the election
// timeout or heartbeat interval changes: raft takes both when a node is
// created and offers no way to change them afterwards.
//
// Ready, Advance and ApplyConfChange are called only by the Ready loop, which
// is also the only goroutine that replaces the node, so they always reach the
// node they are meant for.
type nodeHandle struct {
	mu        sync.RWMutex
	n         raft.Node
	holdVotes time.Time // no vote is granted before this time
}

var _ raft.Node = (*nodeHandle)(nil)

// raftHandle is what raftNode holds once raft has been initialized.
var raftHandle *nodeHandle

func (h *nodeHandle) current() raft.Node {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.n
}

// replace puts n in the place of the running node and returns the old one,
// which the caller stops.  Until hold no vote request is passed on to n.
func (h *nodeHandle) replace(n raft.Node, hold time.Time) raft.Node {
	h.mu.Lock()
	defer h.mu.Unlock()

	old := h.n
	h.n = n
	h.holdVotes = hold
	return old
}

// retry calls f with the running node, again if that node was replaced
// while f waited on it: the caller's request is for whichever node runs.
func (h *nodeHandle) retry(f func(raft.Node) error) error {
	for {
		n := h.current()
		err := f(n)
		if err != raft.ErrStopped || h.current() == n {
			return err
		}
	}
}

// holdsVote says whether a message is a vote request that must not reach the
// node yet.  A follower with a leader does not vote for another node until an
// election timeout has passed without hearing from that leader.  A node that
// has just been replaced has forgotten its leader, so the handle keeps the
// promise for it.  A request made on the leader's instruction is exempt, as
// it is in raft.
func (h *nodeHandle) holdsVote(m raftpb.Message, now time.Time) bool {
	if m.Type != raftpb.MsgVote && m.Type != raftpb.MsgPreVote {
		return false
	}
	if string(m.Context) == campaignTransferContext {
		return false
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	return now.Before(h.holdVotes)
}

func (h *nodeHandle) Tick() { h.current().Tick() }

func (h *nodeHandle) Campaign(ctx context.Context) error {
	return h.retry(func(n raft.Node) error { return n.Campaign(ctx) })
}

func (h *nodeHandle) Propose(ctx context.Context, data []byte) error {
	return h.retry(func(n raft.Node) error { return n.Propose(ctx, data) })
}

func (h *nodeHandle) ProposeConfChange(ctx context.Context, cc raftpb.ConfChangeI) error {
	return h.retry(func(n raft.Node) error { return n.ProposeConfChange(ctx, cc) })
}

func (h *nodeHandle) Step(ctx context.Context, m raftpb.Message) error {
	if h.holdsVote(m, time.Now()) {
		return nil
	}
	return h.retry(func(n raft.Node) error { return n.Step(ctx, m) })
}

func (h *nodeHandle) Ready() <-chan raft.Ready { return h.current().Ready() }

func (h *nodeHandle) Advance() { h.current().Advance() }

func (h *nodeHandle) ApplyConfChange(cc raftpb.ConfChangeI) *raftpb.ConfState {
	return h.current().ApplyConfChange(cc)
}

func (h *nodeHandle) TransferLeadership(ctx context.Context, lead, transferee uint64) {
	h.current().TransferLeadership(ctx, lead, transferee)
}

func (h *nodeHandle) ForgetLeader(ctx context.Context) error {
	return h.retry(func(n raft.Node) error { return n.ForgetLeader(ctx) })
}

func (h *nodeHandle) ReadIndex(ctx context.Context, rctx []byte) error {
	return h.retry(func(n raft.Node) error { return n.ReadIndex(ctx, rctx) })
}

// Status asks again if the node was replaced meanwhile: a stopped node
// answers with an empty Status.
func (h *nodeHandle) Status() raft.Status {
	for {
		n := h.current()
		st := n.Status()
		if h.current() == n {
			return st
		}
	}
}

func (h *nodeHandle) ReportUnreachable(id uint64) { h.current().ReportUnreachable(id) }

func (h *nodeHandle) ReportSnapshot(id uint64, status raft.SnapshotStatus) {
	h.current().ReportSnapshot(id, status)
}

func (h *nodeHandle) Stop() { h.current().Stop() }

// restartStorage is the storage a replacement node starts from.  Storage
// knows the membership only as of its last snapshot, and raft does not hand
// out again the configuration changes below Applied, so the membership as of
// the applied index is supplied here.
type restartStorage struct {
	*PersistentStorage
	conf raftpb.ConfState
}

func (s *restartStorage) InitialState() (raftpb.HardState, raftpb.ConfState, error) {
	hs, _, err := s.PersistentStorage.InitialState()
	return hs, s.conf, err
}

// newTimedNode creates a raft node with the given timing from the state in
// storage.  conf is the membership and applied the index of the last entry
// handed to the state machine, both as the node being replaced left them.
// The term, the vote and the log come from storage, so the new node can
// neither vote twice in a term nor lose an entry it acknowledged.
func newTimedNode(base *raft.Config, storage *PersistentStorage, conf raftpb.ConfState,
	applied uint64, t raftTiming) (raft.Node, error) {
	cfg := *base
	cfg.ElectionTick = t.electionTick
	cfg.HeartbeatTick = t.heartbeatTick
	cfg.Applied = applied
	cfg.Storage = &restartStorage{PersistentStorage: storage, conf: conf}

	return startRaftNode(&cfg, true, nil)
}

// soleVoter says whether id is the only voting member.
func soleVoter(cs raftpb.ConfState, id uint64) bool {
	return len(cs.Voters) == 1 && cs.Voters[0] == id && len(cs.VotersOutgoing) == 0
}

// bootstrapPending is set from the creation of a node that bootstraps a new
// cluster until its first Ready has been processed.  Until then the
// bootstrap exists only inside that node, and replacing the node would lose
// it.  Used by initialization and then only by the Ready loop.
var bootstrapPending bool

// replaceRaftNode replaces the running node by one with timing t.  Only the
// Ready loop calls it, between two Readys, when everything the old node has
// handed out is durable, sent and applied.
//
// What the old node held only in memory is lost, as in a restart of the
// process: a proposal not yet in a Ready, which its caller sees time out,
// and the knowledge of who leads.  A leader comes back as a follower, which
// is why the retimer hands leadership over first.
func replaceRaftNode(t raftTiming) error {
	// Take what the old node has ready, so as little as possible is lost.
	for more := true; more; {
		select {
		case rd := <-raftNode.Ready():
			processReady(rd)
		default:
			more = false
		}
	}
	if stopping() {
		return errStopped
	}

	old := currentRaftTiming()
	lead := raftNode.Status().Lead
	conf := getConfState()

	node, err := newTimedNode(raftConfig, raftStorage, conf, atomic.LoadUint64(&appliedIndex), t)
	if err != nil {
		return err
	}

	// If the old node had a leader, it had promised not to vote for another
	// node for an election timeout, by the old timing.
	var hold time.Time
	if lead != raft.None {
		hold = time.Now().Add(old.electionTimeout())
	}
	raftHandle.replace(node, hold).Stop()

	raftConfig.ElectionTick = t.electionTick
	raftConfig.HeartbeatTick = t.heartbeatTick
	setRaftTimingInForce(t)
	readyStats.restarted()
	leases.observe(0, 0)
	snapshotSends.observe(0)

	// The new node knows no leader until it hears from one.
	clusterStateMu.Lock()
	clusterState.LeaderID = 0
	clusterState.State = raft.StateFollower.String()
	clusterStateMu.Unlock()

	// Alone, it has nobody to wait for.
	if soleVoter(conf, raftConfig.ID) {
		node.Campaign(raftCtx)
	}
	return nil
}

// retimePollInterval is how often the Ready loop looks whether a leader has
// handed over before its node is replaced.
const retimePollInterval = 20 * time.Millisecond

// retimer is the Ready loop's progress on a requested change of timing.
//
// A change of the tick alone needs no new node.  Otherwise the node is
// replaced, and a leader first hands leadership to the most up to date
// follower it can reach, so that the cluster is not left waiting an election
// timeout for a leader that has gone.  If nobody can take over, or the
// transfer does not complete, the node is replaced anyway and the others
// elect a leader in the usual way.
type retimer struct {
	target       raftTiming
	started      bool
	handoffTried bool
	deadline     time.Time // a leader waits no longer than this to hand over
}

// step carries the request forward.  It returns false if it has to be called
// again shortly.
func (rt *retimer) step(now time.Time) bool {
	raftTimingMu.Lock()
	want := raftTimingWanted
	cur := raftTimingInForce
	raftTimingMu.Unlock()

	if want == cur {
		rt.started = false
		return settleRaftTiming(want)
	}
	if bootstrapPending {
		return false
	}

	if want.electionTick == cur.electionTick && want.heartbeatTick == cur.heartbeatTick {
		setRaftTimingInForce(want)
		logInfo("raft tick interval changed from %v to %v (election timeout %v, heartbeat interval %v)",
			cur.tick, want.tick, want.electionTimeout(), want.heartbeatInterval())
		rt.started = false
		return settleRaftTiming(want)
	}

	if !rt.started || rt.target != want {
		*rt = retimer{target: want, started: true, deadline: now.Add(2 * cur.electionTimeout())}
	}

	st := raftNode.Status()
	if st.RaftState == raft.StateLeader && now.Before(rt.deadline) {
		if st.LeadTransferee != raft.None {
			return false
		}
		if !rt.handoffTried {
			rt.handoffTried = true
			heard := func(id uint64) bool { return peerHeardRecently(id, now) }
			if target, err := pickTransferTarget(st, heard); err == nil {
				logInfo("handing leadership to node %d before changing the raft timing", target)
				raftNode.TransferLeadership(raftCtx, st.ID, target)
				return false
			}
		}
	}

	if err := replaceRaftNode(want); err != nil {
		logError("raft timing not changed, election timeout %v and heartbeat interval %v "+
			"remain in force: %v", cur.electionTimeout(), cur.heartbeatInterval(), err)
	} else {
		logInfo("raft timing changed: election timeout %v (was %v), heartbeat interval %v (was %v), "+
			"tick interval %v (was %v)", want.electionTimeout(), cur.electionTimeout(),
			want.heartbeatInterval(), cur.heartbeatInterval(), want.tick, cur.tick)
	}
	rt.started = false
	return settleRaftTiming(want)
}

// tickLoop drives raft's logical clock, one Tick() every tick interval.
//
// The election timeout and heartbeat interval are counted in ticks on the
// assumption that a tick happens every tick interval.  Ticking from the
// background worker's loop broke that assumption whenever the worker was busy
// (a command, a startup delay): a leader that stops ticking stops sending
// heartbeats and loses its leadership.  A goroutine of its own keeps ticking
// whatever the worker is doing.
func tickLoop(node raft.Node, ctx context.Context, stop <-chan struct{}) {
	interval := time.Duration(raftTickNanos.Load())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			// A reload may have changed the tick.
			if d := time.Duration(raftTickNanos.Load()); d != interval && d > 0 {
				interval = d
				ticker.Reset(d)
			}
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
	logInfo("Ready processing loop started")

	// Safety check
	if raftNode == nil {
		logError("raftNode is nil in processing loop")
		return
	}

	logInfo("Ready processing loop initialized (raftNode confirmed)")

	var rt retimer
	var poll <-chan time.Time

	for {
		select {
		case <-raftCtx.Done():
			logInfo("Ready processing loop stopping (context done)")
			return
		case <-stopChan:
			logInfo("Ready processing loop stopping (stop signal)")
			return
		case rd := <-raftNode.Ready():
			debugLog("DEBUG - Received Ready message from Raft node")
			processReady(rd)
		case result := <-checkpointDone:
			finishCheckpoint(result)
		case <-retimeWake:
		case <-poll:
		}

		// A change of timing is carried out here, between two Readys.
		poll = nil
		if raftTimingPending.Load() && !rt.step(time.Now()) {
			poll = time.After(retimePollInterval)
		}
	}
}

// persistReady makes the snapshot, entries and HardState of a Ready durable,
// with one write and one sync.  It can be called again for the same Ready
// after a failure.
func persistReady(rd raft.Ready) error {
	if err := raftStorage.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
		return err
	}
	if !raft.IsEmptySnap(rd.Snapshot) {
		logInfo("installed snapshot at index %d, term %d",
			rd.Snapshot.Metadata.Index, rd.Snapshot.Metadata.Term)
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
	debugLog("processing ready: messages=%d, entries=%d, committed=%d, hardstate=%v, snapshot=%v. current raft status: state=%s, term=%d, lead=%d",
		len(rd.Messages), len(rd.Entries), len(rd.CommittedEntries), !raft.IsEmptyHardState(rd.HardState), !raft.IsEmptySnap(rd.Snapshot),
		status.RaftState.String(), status.Term, status.Lead)

	if raftStorage == nil {
		logError("raftStorage is nil, cannot process Ready")
		return
	}
	readyStats.observe(rd, raftConfig.ID, time.Now())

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

	noteAppended(rd.Entries)

	// Tell whoever proposed a configuration change that raft has ignored it.
	if atomic.LoadInt32(&applyWaiterRefs) > 0 && confChangeIgnored(raftStorage, rd.Entries) {
		failConfWaiters(errConfChangePending)
	}

	// Read indexes that raft has confirmed.  The entries of this Ready are
	// in storage by now, which the check of the index needs.
	for _, rs := range rd.ReadStates {
		if readIndexUsable(raftStorage, rs.Index, status.Term) {
			readIndexes.answered(rs)
		}
	}

	// 4. Send outgoing messages.
	debugLog("About to send %d messages...", len(rd.Messages))
	for _, msg := range rd.Messages {
		if passedOn(msg, raftConfig.ID) {
			debugLog("not passing on %s from node %d", msg.Type, msg.From)
			continue
		}
		if withholdReadMessage(msg, raftConfig.ID, raftStorage) {
			debugLog("not sending %s to node %d", msg.Type, msg.To)
			continue
		}
		deliverMessage(msg)
	}
	if len(rd.Messages) > 0 {
		debugLog("Sent %d messages", len(rd.Messages))
	}

	// 5a. Apply the snapshot to the state machine.  The restore is queued
	//     ahead of this Ready's committed entries, which all come after the
	//     snapshot, and behind every entry queued before; appliedIndex then
	//     moves to the snapshot's index, so no entry it covers is queued
	//     afterwards.
	if !raft.IsEmptySnap(rd.Snapshot) {
		if !queueSnapshotRestore(rd.Snapshot, true) {
			logInfo("stopping with a snapshot not yet applied, not advancing")
			return
		}
		atomic.StoreUint64(&appliedIndex, rd.Snapshot.Metadata.Index)
		snapshotReplaced(rd.Snapshot.Metadata.Term, rd.Snapshot.Metadata.Index)
		// The snapshot stands in for the configuration changes it covers,
		// so the membership and each member's role come from it, and the
		// transport and the saved addresses follow.
		prev := getConfState()
		setConfState(rd.Snapshot.Metadata.ConfState)
		adoptSnapshotMembership(prev, getConfState())
		if rd.Snapshot.Metadata.Index > snapshotLastIndex {
			snapshotLastIndex = rd.Snapshot.Metadata.Index
		}
		logInfo("Snapshot applied, appliedIndex updated to %d", rd.Snapshot.Metadata.Index)
	}

	// 5b. Apply committed entries to the state machine. applyEntry() owns the
	//     appliedIndex update (atomically) for each entry type.
	if len(rd.CommittedEntries) > 0 {
		debugLog("Applying %d committed entries. Current applied index: %d", len(rd.CommittedEntries), atomic.LoadUint64(&appliedIndex))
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
		debugLog("Applied %d committed entries", len(rd.CommittedEntries))
	}

	// 6. After all local processing, advance the Raft node.
	raftNode.Advance()
	bootstrapPending = false

	// 7. Snapshot and compact once enough entries have accumulated.
	//
	// Without that the log would grow without bound.  The writing is done
	// elsewhere, see startCheckpoint().
	maybeCompactLog()
	status = raftNode.Status() // Get updated status after Advance
	debugLog("post-advance raft status: state=%s, term=%d, lead=%d",
		status.RaftState.String(), status.Term, status.Lead)

	// A leader keeps the time of the leases, from when it began to lead.
	if status.RaftState == raft.StateLeader {
		leases.observe(status.Term, currentRaftTiming().electionTimeout())
		snapshotSends.observe(status.Term)
	} else {
		leases.observe(0, 0)
		snapshotSends.observe(0)
	}

	// Update clusterState.LeaderID and CurrentTerm based on the current Raft status.
	clusterStateMu.Lock()
	defer clusterStateMu.Unlock()
	if status.RaftState == raft.StateLeader {
		clusterState.LeaderID = status.ID
	} else if status.Lead != 0 {
		clusterState.LeaderID = status.Lead
	} else {
		clusterState.LeaderID = 0 // No leader elected yet or unknown
	}
	clusterState.CurrentTerm = status.Term
	clusterState.State = status.RaftState.String()
	debugLog("Shared memory updated: LeaderID=%d, CurrentTerm=%d, State=%s", clusterState.LeaderID, clusterState.CurrentTerm, clusterState.State)

	// Update clusterState.Nodes from Status().Progress. Reads of the shared
	// 'nodes' map must be done under nodesMutex; add_peer/remove_peer and
	// updateTransportMembership write it concurrently.
	currentNodes := make(map[uint64]string)
	nodesMutex.RLock()
	for id := range status.Progress {
		if addr, ok := nodes[id]; ok {
			currentNodes[id] = addr
		} else {
			debugLog("Node %d in Raft progress but not in local nodes map", id)
		}
	}
	if _, ok := currentNodes[raftConfig.ID]; !ok {
		if addr, ok := nodes[raftConfig.ID]; ok {
			currentNodes[raftConfig.ID] = addr
		}
	}
	nodesMutex.RUnlock()
	clusterState.Nodes = currentNodes
	debugLog("clusterState.Nodes updated. Current nodes: %v", clusterState.Nodes)
}

// maxWaitingProposals is how many proposals of other members may wait to be
// stepped, and forwardedProposalWait how long raft may take over one.
const (
	maxWaitingProposals   = 256
	forwardedProposalWait = 100 * time.Millisecond
)

// stepProposals hands the proposals that other members have passed on to raft.
//
// raft takes any other message at once, but keeps the caller waiting with a
// proposal for as long as it knows no leader.  messageReceiver must not wait
// for that, because raft hears of a leader only through it.  A proposal may be
// lost at any time, and its proposer allows for that, so one that arrives
// while there is no leader is dropped.  The time limit is for a leader that is
// lost just then.
func stepProposals(proposals <-chan raftpb.Message) {
	for {
		select {
		case <-raftCtx.Done():
			return
		case <-stopChan:
			return
		case msg := <-proposals:
			node, ok := liveNode()
			if !ok || node.Status().Lead == raft.None {
				debugLog("dropped a proposal from node %d: no leader is known", msg.From)
				continue
			}
			ctx, cancel := context.WithTimeout(raftCtx, forwardedProposalWait)
			if err := node.Step(ctx, msg); err != nil {
				debugLog("dropped a proposal from node %d: %v", msg.From, err)
			}
			cancel()
		}
	}
}

// Message receiver routes all messages through main loop
func messageReceiver() {
	logInfo("Message receiver started (routing to main loop)")

	proposals := make(chan raftpb.Message, maxWaitingProposals)
	runGoroutine(func() { stepProposals(proposals) })

	for {
		select {
		case <-stopChan:
			logInfo("Message receiver stopped")
			return
		case msg := <-messageChan:
			if msg.Type == raftpb.MsgProp {
				select {
				case proposals <- msg:
				default:
					debugLog("dropped a proposal from node %d: too many are waiting", msg.From)
				}
				atomic.AddInt64(&messagesProcessed, 1)
				continue
			}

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

// ============================================================================
// CONSISTENT READS - raft's read index
// ============================================================================
//
// A linearizable read needs two things: a read index, which is the leader's
// commit index at a moment when a majority of the voters confirmed that it
// was the leader, and a store that has applied the log up to that index.
//
// readIndexer obtains read indexes in rounds.  Everybody who asked before a
// round began is answered by it, so the number of readers does not change the
// number of messages.  SQL functions ask through shared memory (see
// pgraft_read.h); Go code calls linearizableRead.
//
// raft gives no sign when a request comes to nothing: it drops one made while
// no leader is known, and a request or its answer may be lost on the way, or
// with the leader when that changes.  So a round repeats its request until it
// is answered.  Whoever waits gives up when its own time is over, with an
// error; there is no path that answers without a confirmed index.
const (
	// readRetryInterval is how long a request may go unanswered before it is
	// made again.
	readRetryInterval = 250 * time.Millisecond
	// readLeaderPoll is how often to look for a leader while none is known.
	readLeaderPoll = 50 * time.Millisecond

	// How often to look for requests from SQL functions, which cannot wake a
	// goroutine: often for a while after the last one, then less so.
	readPollBusy  = time.Millisecond
	readPollIdle  = 10 * time.Millisecond
	readBusyAfter = time.Second

	// storePollInterval is how often linearizableRead looks whether the
	// store has reached the read index.
	storePollInterval = 2 * time.Millisecond
)

var (
	errReadNotConfirmed = errors.New("no leader confirmed the read in time")
	errReadNotApplied   = errors.New("this node did not catch up with the read in time")
)

// readRound is one round, joined by the Go callers it will answer.
type readRound struct {
	done  chan struct{} // closed when index or err is set
	index uint64
	err   error
}

type readIndexer struct {
	mu      sync.Mutex
	next    *readRound // the round that has not begun yet, if anybody joined
	stopped bool
	id      []byte      // the request being made, or nil
	answer  chan uint64 // receives its read index
	wake    chan struct{}

	// Used only by the goroutine in run.  A leader tells requests apart by
	// their bytes alone, whichever node they come from, and an answer from
	// before a restart may still be on its way.  So every request carries the
	// node's ID, a number drawn at random when the process starts, and a
	// sequence number.
	prefix []byte
	seq    uint64
}

func newReadIndexer() *readIndexer {
	return &readIndexer{wake: make(chan struct{}, 1)}
}

var readIndexes = newReadIndexer()

// readsRequested and readsServed connect the rounds to the backends.
func readsRequested() uint64 {
	return uint64(C.pgraft_read_requested_from_go())
}

func readsServed(ticket, index uint64) {
	C.pgraft_read_served_from_go(C.ulonglong(ticket), C.ulonglong(index))
}

// storePosition is the index up to which the store reflects the raft log.
func storePosition() uint64 {
	return uint64(C.pgraft_log_position_from_go())
}

// storeRevision is the store revision.
func storeRevision() int64 {
	return int64(C.pgraft_revision_from_go())
}

// linearizableRead waits until this node's store holds every write that was
// committed anywhere in the cluster before the call.  A read of the store
// that starts after it returns nil is linearizable.  It returns the read
// index.  The wait ends with ctx, which should have a deadline.
//
// It works on any member that receives the log, and may be called from any
// number of goroutines at once.
func linearizableRead(ctx context.Context) (uint64, error) {
	if _, ok := liveNode(); !ok {
		return 0, errStopped
	}
	index, err := readIndexes.readIndex(ctx)
	if err != nil {
		return 0, err
	}
	return index, waitForPosition(ctx, index, storePosition)
}

// waitForPosition waits until position has reached index.
func waitForPosition(ctx context.Context, index uint64, position func() uint64) error {
	if position() >= index {
		return nil
	}
	ticker := time.NewTicker(storePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", errReadNotApplied, ctx.Err())
		case <-ticker.C:
			if position() >= index {
				return nil
			}
		}
	}
}

// readIndex returns a read index obtained by a round that began after the
// call.
func (ri *readIndexer) readIndex(ctx context.Context) (uint64, error) {
	ri.mu.Lock()
	if ri.stopped {
		ri.mu.Unlock()
		return 0, errStopped
	}
	if ri.next == nil {
		ri.next = &readRound{done: make(chan struct{})}
	}
	round := ri.next
	ri.mu.Unlock()

	select {
	case ri.wake <- struct{}{}:
	default:
	}

	select {
	case <-round.done:
		return round.index, round.err
	case <-ctx.Done():
		return 0, fmt.Errorf("%w: %v", errReadNotConfirmed, ctx.Err())
	}
}

// run carries out the rounds until raft stops.  requested returns the number
// of the last request made through shared memory, and served is told the last
// number a round has answered, with its read index.
func (ri *readIndexer) run(node raft.Node, ctx context.Context, stop <-chan struct{},
	requested func() uint64, served func(ticket, index uint64)) {
	defer ri.shutdown()

	var lastServed uint64
	var lastRound time.Time
	timer := time.NewTimer(readPollIdle)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ri.wake:
		case <-timer.C:
		}

		// Those who have asked by now are answered by this round, and only
		// they: its index may be older than what a later caller must see.
		ticket := requested()
		ri.mu.Lock()
		round := ri.next
		ri.next = nil
		ri.mu.Unlock()

		if ticket != lastServed || round != nil {
			index, err := ri.obtain(node, ctx, stop)
			if round != nil {
				round.index, round.err = index, err
				close(round.done)
			}
			if err != nil {
				return
			}
			if ticket != lastServed {
				served(ticket, index)
				lastServed = ticket
			}
			lastRound = time.Now()
		}

		if time.Since(lastRound) < readBusyAfter {
			timer.Reset(readPollBusy)
		} else {
			timer.Reset(readPollIdle)
		}
	}
}

// shutdown fails whoever is waiting for a round that will not take place.
func (ri *readIndexer) shutdown() {
	ri.mu.Lock()
	defer ri.mu.Unlock()

	ri.stopped = true
	if ri.next != nil {
		ri.next.err = errStopped
		close(ri.next.done)
		ri.next = nil
	}
}

// obtain gets one read index from raft, repeating the request until it is
// answered.  Every repetition is the same request, so an answer to any of
// them will do: each was made after the round began.  It fails only when
// raft is stopped.
func (ri *readIndexer) obtain(node raft.Node, ctx context.Context, stop <-chan struct{}) (uint64, error) {
	id, answer, err := ri.begin(node.Status().ID)
	if err != nil {
		return 0, err
	}
	defer ri.end()

	for {
		wait := readLeaderPoll
		if node.Status().Lead != raft.None {
			wait = readRetryInterval
			stepCtx, cancel := context.WithTimeout(ctx, readRetryInterval)
			if err := node.ReadIndex(stepCtx, id); err != nil {
				debugLog("read index request not accepted: %v", err)
			}
			cancel()
		}

		timer := time.NewTimer(wait)
		select {
		case index := <-answer:
			timer.Stop()
			return index, nil
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return 0, errStopped
		case <-stop:
			timer.Stop()
			return 0, errStopped
		}
	}
}

// begin makes up the next request and starts listening for its answer.
func (ri *readIndexer) begin(self uint64) ([]byte, <-chan uint64, error) {
	if ri.prefix == nil {
		prefix := make([]byte, 16)
		binary.BigEndian.PutUint64(prefix, self)
		if _, err := rand.Read(prefix[8:]); err != nil {
			return nil, nil, fmt.Errorf("no random number for read requests: %w", err)
		}
		ri.prefix = prefix
	}
	ri.seq++
	id := binary.BigEndian.AppendUint64(slices.Clone(ri.prefix), ri.seq)
	answer := make(chan uint64, 1)

	ri.mu.Lock()
	ri.id, ri.answer = id, answer
	ri.mu.Unlock()
	return id, answer, nil
}

func (ri *readIndexer) end() {
	ri.mu.Lock()
	ri.id, ri.answer = nil, nil
	ri.mu.Unlock()
}

// answered takes a read index from raft.  One that belongs to an earlier
// request is ignored.  It never blocks: the Ready loop calls it.
func (ri *readIndexer) answered(rs raft.ReadState) {
	ri.mu.Lock()
	defer ri.mu.Unlock()

	if ri.id == nil || !bytes.Equal(rs.RequestCtx, ri.id) {
		return
	}
	select {
	case ri.answer <- rs.Index:
	default:
	}
}

// readIndexUsable says whether a read index is safe to use, given the term
// this node is in.
//
// A leader knows how far the log is committed only once it has committed an
// entry of its own term.  raft waits for that, except when the leader is the
// only voter: then it answers with whatever commit index it has.  That can be
// too low just after the other voters were removed.  A read index from a
// leader that has committed in its term is always that of an entry of that
// term, so check that.  A follower may not have the entry yet, and then
// relies on the leader's own check in withholdReadMessage.
func readIndexUsable(st raft.Storage, index, term uint64) bool {
	entryTerm, err := st.Term(index)
	return err != nil || entryTerm == term
}

// withholdReadMessage says whether an outgoing message of the read index
// protocol must not be sent.  Whoever waits for it repeats its request.
//
// An answer is withheld when its index is not safe to use.  So is another
// node's request, which raft passes on when this node has stopped being the
// leader: peers accept only messages that come from the node they are
// connected to, and close the connection on any other.
func withholdReadMessage(msg raftpb.Message, self uint64, st raft.Storage) bool {
	switch msg.Type {
	case raftpb.MsgReadIndex:
		return msg.From != self
	case raftpb.MsgReadIndexResp:
		entryTerm, err := st.Term(msg.Index)
		return err != nil || entryTerm != msg.Term
	}
	return false
}

// passedOn says whether an outgoing message is another node's proposal, which
// raft passes on when this node has stopped being the leader.  It keeps the
// name of the original sender, and peers close the connection on a message
// that does not come from the node they are connected to.  A proposal may be
// lost at any time, so not sending it is safe.
func passedOn(msg raftpb.Message, self uint64) bool {
	return msg.Type == raftpb.MsgProp && msg.From != self
}

// Return codes of the proposing entry points (pgraft_go_append_start,
// pgraft_go_append_poll, pgraft_go_add_peer, pgraft_go_remove_peer).  After
// proposeTimedOut and proposeStopped the entry may still be committed; after
// the other negative codes it cannot be.
const (
	proposePending    = 1  // only from the poll functions: no outcome yet
	proposeNotRunning = -1 // raft is not running
	proposeTooLarge   = -2 // payload exceeds what can be applied
	proposeFailed     = -3 // raft refused the proposal
	proposeTimedOut   = -4 // not applied in time
	proposeStopped    = -5 // shut down while waiting

	// Membership changes only; pgraft.c gives each its own message.
	proposeNotCaughtUp = -6 // the learner is too far behind to be promoted
	proposeWrongRole   = -7 // the member does not have the role required

	proposeLastVoter     = -8 // the cluster would be left without a voter
	proposeChangePending = -9 // an earlier membership change is not finished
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
	errReplaced     = errors.New("replaced in the log by an entry of a later leader")
	errPassedOver   = errors.New("a snapshot covers the entry, which may be in it")

	errLastVoter         = errors.New("the cluster would be left without a voting member")
	errConfChangePending = errors.New("an earlier membership change is still in progress")
)

// proposeErrorCode maps an error from proposeAndWait or
// proposeConfChangeAndWait to the code returned to C.
//
// raft's Propose gives up with the error of its context, or ErrStopped, both
// before raft has taken the proposal and after, and does not tell which.  Only
// an error that raft itself answered with, such as ErrProposalDropped, means
// that the entry is not in the log.
func proposeErrorCode(err error) C.int {
	switch {
	case errors.Is(err, errApplyTimeout), errors.Is(err, errPassedOver),
		errors.Is(err, context.DeadlineExceeded):
		return proposeTimedOut
	case errors.Is(err, errStopped), errors.Is(err, raft.ErrStopped),
		errors.Is(err, context.Canceled):
		return proposeStopped
	case errors.Is(err, errLastVoter):
		return proposeLastVoter
	case errors.Is(err, errConfChangePending):
		return proposeChangePending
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

// Member roles, as reported in the node list.
const (
	roleVoter   = "voter"
	roleLearner = "learner"
)

// memberRole returns the role id has in the configuration, or "" if it is
// not a member.  A member on either side of a joint configuration's voters
// still votes.
func memberRole(cfg tracker.Config, id uint64) string {
	if _, ok := cfg.Voters[0][id]; ok {
		return roleVoter
	}
	if _, ok := cfg.Voters[1][id]; ok {
		return roleVoter
	}
	if isMember(cfg, id) {
		return roleLearner
	}
	return ""
}

// confStateRole is memberRole for a member of a saved configuration.
func confStateRole(cs raftpb.ConfState, id uint64) string {
	for _, list := range [][]uint64{cs.Learners, cs.LearnersNext} {
		for _, learner := range list {
			if learner == id {
				// A member being demoted keeps its vote until the joint
				// configuration is left.
				for _, voter := range cs.VotersOutgoing {
					if voter == id {
						return roleVoter
					}
				}
				return roleLearner
			}
		}
	}
	return roleVoter
}

// Waiters for proposals to be applied.  A data proposal is matched by its
// payload (every payload carries a client id and a timestamp), a
// configuration change by its type and node.  Each key holds a FIFO of
// waiters so that identical payloads are matched in order.  A waiter receives
// the error its proposal ended with, or nil from the closed channel.
var (
	applyWaitMu     sync.Mutex
	dataWaiters     = make(map[string][]chan error)
	confWaiters     = make(map[string][]chan error)
	applyWaiterRefs int32 // number of registered waiters, read without the lock

	// Where the log of this node got the entries of dataWaiters.  A waiter
	// is missing here until its entry has been appended.
	waiterEntries = make(map[chan error]logPosition)
)

type logPosition struct {
	term, index uint64
}

func confWaitKey(t raftpb.ConfChangeType, id uint64) string {
	return fmt.Sprintf("%d/%d", int32(t), id)
}

func addWaiter(m map[string][]chan error, key string) chan error {
	ch := make(chan error, 1)
	applyWaitMu.Lock()
	m[key] = append(m[key], ch)
	atomic.AddInt32(&applyWaiterRefs, 1)
	applyWaitMu.Unlock()
	return ch
}

// dropWaiter removes ch, returning false if it was already notified.
func dropWaiter(m map[string][]chan error, key string, ch chan error) bool {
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
			delete(waiterEntries, ch)
			atomic.AddInt32(&applyWaiterRefs, -1)
			return true
		}
	}
	return false
}

// notifyWaiter wakes the oldest waiter for key, if any, with err.
func notifyWaiter(m map[string][]chan error, key string, err error) {
	if atomic.LoadInt32(&applyWaiterRefs) == 0 {
		return
	}
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	list, ok := m[key]
	if !ok {
		return
	}
	if err != nil {
		list[0] <- err
	}
	close(list[0])
	delete(waiterEntries, list[0])
	if len(list) == 1 {
		delete(m, key)
	} else {
		m[key] = list[1:]
	}
	atomic.AddInt32(&applyWaiterRefs, -1)
}

// noteAppended records the position of each of entries, which have just been
// appended to the log, that a waiter waits for.
func noteAppended(entries []raftpb.Entry) {
	if atomic.LoadInt32(&applyWaiterRefs) == 0 {
		return
	}
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	for i := range entries {
		e := &entries[i]
		if e.Type != raftpb.EntryNormal || len(e.Data) == 0 {
			continue
		}
		for _, ch := range dataWaiters[string(e.Data)] {
			if _, ok := waiterEntries[ch]; !ok {
				waiterEntries[ch] = logPosition{e.Term, e.Index}
				break
			}
		}
	}
}

// endWaiters ends, with the error that outcome returns, the wait for every
// data entry in the log for which that is not nil.
func endWaiters(outcome func(logPosition) error) {
	if atomic.LoadInt32(&applyWaiterRefs) == 0 {
		return
	}
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	for key, list := range dataWaiters {
		var left []chan error
		for _, ch := range list {
			pos, ok := waiterEntries[ch]
			if !ok {
				left = append(left, ch)
				continue
			}
			err := outcome(pos)
			if err == nil {
				left = append(left, ch)
				continue
			}
			ch <- err
			close(ch)
			delete(waiterEntries, ch)
			atomic.AddInt32(&applyWaiterRefs, -1)
		}
		if len(left) == 0 {
			delete(dataWaiters, key)
		} else {
			dataWaiters[key] = left
		}
	}
}

// failReplaced ends the wait for every entry that cannot be committed any
// more, now that the one at term and index is.  Entries are committed in the
// order of the log, in which terms never go down, so these are the entries of
// an earlier term, and any other entry up to that index.
func failReplaced(term, index uint64) {
	endWaiters(func(pos logPosition) error {
		if pos == (logPosition{term, index}) {
			return nil
		}
		if pos.term < term || pos.index <= index {
			return errReplaced
		}
		return nil
	})
}

// snapshotReplaced is failReplaced for a snapshot that takes the place of the
// log up to term and index.  An entry it covers may be part of it.
func snapshotReplaced(term, index uint64) {
	endWaiters(func(pos logPosition) error {
		if pos.index <= index {
			return errPassedOver
		}
		if pos.term < term {
			return errReplaced
		}
		return nil
	})
}

// waitApplied waits for ch to be closed, giving up after applyTimeout or on
// shutdown.  On giving up it unregisters the waiter; if that finds the waiter
// already notified, that outcome stands.
func waitApplied(m map[string][]chan error, key string, ch chan error) error {
	timer := time.NewTimer(applyTimeout)
	defer timer.Stop()

	var err error
	select {
	case err := <-ch:
		return err
	case <-timer.C:
		err = errApplyTimeout
	case <-raftCtx.Done():
		err = errStopped
	case <-stopChan:
		err = errStopped
	}
	if !dropWaiter(m, key, ch) {
		return <-ch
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
	countProposal(err)
	if err != nil {
		dropWaiter(dataWaiters, key, ch)
		return fmt.Errorf("proposal not accepted: %w", err)
	}

	return waitApplied(dataWaiters, key, ch)
}

// failConfWaiters wakes every waiter for a configuration change with err.
func failConfWaiters(err error) {
	applyWaitMu.Lock()
	defer applyWaitMu.Unlock()

	for key, list := range confWaiters {
		for _, ch := range list {
			ch <- err
			close(ch)
			atomic.AddInt32(&applyWaiterRefs, -1)
		}
		delete(confWaiters, key)
	}
}

// confChangeIgnored says whether raft has put an empty entry in the place of
// a configuration change, which it does, without an error, while an earlier
// change is not applied yet.  entries have just been appended to st.  The only
// other empty entry is the first one of a leader's term.
func confChangeIgnored(st raft.Storage, entries []raftpb.Entry) bool {
	for i := range entries {
		e := &entries[i]
		if e.Type != raftpb.EntryNormal || len(e.Data) > 0 {
			continue
		}
		if i > 0 {
			if entries[i-1].Term == e.Term {
				return true
			}
		} else if term, err := st.Term(e.Index - 1); err == nil && term == e.Term {
			return true
		}
	}
	return false
}

// changeConf returns the configuration that results from applying cc to the
// one in trk, by the same steps as raft.  raft panics if there is an error;
// see acceptConfChange.
func changeConf(trk tracker.ProgressTracker, last uint64, cc raftpb.ConfChangeV2) (tracker.Config, tracker.ProgressMap, error) {
	changer := confchange.Changer{Tracker: trk, LastIndex: last}
	if cc.LeaveJoint() {
		return changer.LeaveJoint()
	}
	if autoLeave, ok := cc.EnterJoint(); ok {
		return changer.EnterJoint(autoLeave, cc.Changes...)
	}
	return changer.Simple(cc.Changes...)
}

// acceptConfChange returns an error if cc cannot be applied to the
// configuration cfg, errLastVoter if that is because no voter would be left.
//
// The answer depends on nothing but the two, so every node comes to the same
// one for a change in the log.
func acceptConfChange(cfg tracker.Config, cc raftpb.ConfChangeV2) error {
	trk := tracker.MakeProgressTracker(1, 0)
	trk.Config = cfg
	restored, prs, err := confchange.Restore(
		confchange.Changer{Tracker: tracker.MakeProgressTracker(1, 0)}, trk.ConfState())
	if err != nil {
		return fmt.Errorf("the current configuration is not valid: %v", err)
	}
	trk.Config, trk.Progress = restored, prs

	if _, _, err := changeConf(trk, 0, cc); err != nil {
		if removesAllVoters(cfg, cc) {
			return errLastVoter
		}
		return err
	}
	return nil
}

// removesAllVoters says whether cc takes the vote from every voter of cfg and
// gives it to nobody.
func removesAllVoters(cfg tracker.Config, cc raftpb.ConfChangeV2) bool {
	voters := make(map[uint64]bool)
	for id := range cfg.Voters[0] {
		voters[id] = true
	}
	for _, c := range cc.Changes {
		if c.NodeID == raft.None {
			continue
		}
		switch c.Type {
		case raftpb.ConfChangeAddNode:
			voters[c.NodeID] = true
		case raftpb.ConfChangeRemoveNode, raftpb.ConfChangeAddLearnerNode:
			delete(voters, c.NodeID)
		}
	}
	return len(voters) == 0
}

// lastConfIndex is the index of the last configuration change applied.
var lastConfIndex atomic.Uint64

// confSettlePoll is how often waitConfSettled looks.
const confSettlePoll = 10 * time.Millisecond

// waitConfSettled waits until raft counts the last configuration change as
// applied.  That is a moment after its waiter has been told, and until then
// raft would ignore another change.
func waitConfSettled(ctx context.Context, node raft.Node) error {
	for node.Status().Applied < lastConfIndex.Load() {
		select {
		case <-ctx.Done():
			if raftCtx.Err() != nil {
				return errStopped
			}
			return errConfChangePending
		case <-stopChan:
			return errStopped
		case <-time.After(confSettlePoll):
		}
	}
	return nil
}

// confChangeMu serializes the configuration changes proposed from this node.
// raft accepts one pending change at a time and silently turns a second one
// into an empty entry, so the next change is proposed only once the previous
// one has been applied.  A change whose caller gave up waiting may still be
// pending then; confChangeIgnored notices that.
var confChangeMu sync.Mutex

// proposeConfChangeAndWait proposes a configuration change and waits until
// it has been applied.  A change that would leave the cluster without a voter
// is refused.
func proposeConfChangeAndWait(node raft.Node, cc raftpb.ConfChange) error {
	confChangeMu.Lock()
	defer confChangeMu.Unlock()

	ctx, cancel := context.WithTimeout(raftCtx, proposeTimeout)
	defer cancel()

	if err := waitConfSettled(ctx, node); err != nil {
		return err
	}

	// raft accepts the change only if every earlier one has been applied, so
	// it is applied to the configuration raft holds now.
	if err := acceptConfChange(node.Status().Config, cc.AsV2()); err != nil {
		return err
	}

	key := confWaitKey(cc.Type, cc.NodeID)
	ch := addWaiter(confWaiters, key)

	err := node.ProposeConfChange(ctx, cc)
	countProposal(err)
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

// maxProposalBytes returns the largest payload that can be proposed, which
// is pgraft.max_request_bytes.
func maxProposalBytes() int {
	return int(C.pgraft_apply_max_payload_from_go())
}

// checkProposalSize refuses a payload larger than pgraft.max_request_bytes.
// The limit applies to what this node proposes.  An entry that is already
// committed is applied whatever its size.
func checkProposalSize(n int) error {
	if limit := maxProposalBytes(); n > limit {
		return fmt.Errorf("entry of %d bytes exceeds pgraft.max_request_bytes (%d)", n, limit)
	}
	return nil
}

// cEntryCopy returns a malloc'd copy of data followed by a NUL, which the C
// side treats as a string.
func cEntryCopy(data []byte) unsafe.Pointer {
	p := C.malloc(C.size_t(len(data) + 1))
	if p == nil {
		return nil
	}
	buf := unsafe.Slice((*byte)(p), len(data)+1)
	copy(buf, data)
	buf[len(data)] = 0
	return p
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
	// An entry that does not fit in a slot of the queue is handed over as a
	// malloc'd copy, which the worker frees once it has applied the entry.
	var large unsafe.Pointer
	if len(entry.Data) > int(C.pgraft_apply_inline_payload_from_go()) {
		for large == nil {
			if large = cEntryCopy(entry.Data); large != nil {
				break
			}
			logError("out of memory for committed entry %d (%d bytes), retrying",
				entry.Index, len(entry.Data))
			select {
			case <-raftCtx.Done():
				return false
			case <-stopChan:
				return false
			case <-time.After(time.Second):
			}
		}
	}

	waited := false
	for {
		var rc C.int
		if large != nil {
			rc = C.pgraft_enqueue_large_for_apply_from_go(C.ulonglong(entry.Index),
				C.ulonglong(entry.Term), (*C.char)(large), C.ulong(len(entry.Data)))
		} else {
			rc = C.pgraft_enqueue_for_apply_from_go(C.ulonglong(entry.Index),
				C.ulonglong(entry.Term), (*C.char)(unsafe.Pointer(&entry.Data[0])), C.ulong(len(entry.Data)))
		}

		switch int(rc) {
		case applyEnqueued:
			if waited {
				debugLog("apply queue has room again at entry %d", entry.Index)
			}
			return true
		case applyTooLarge:
			// Not reached: large entries go by pointer.  Kept so that a
			// mismatch between the two sides skips the entry on every node
			// alike instead of stalling.
			logError("committed entry %d is %d bytes, more than a slot of the apply "+
				"queue holds; skipping it", entry.Index, len(entry.Data))
			return true
		}

		if !waited {
			debugLog("apply queue full at entry %d, waiting for the worker", entry.Index)
			waited = true
		}
		select {
		case <-raftCtx.Done():
			if large != nil {
				C.free(large)
			}
			return false
		case <-stopChan:
			if large != nil {
				C.free(large)
			}
			return false
		case <-time.After(applyRetryDelay):
		}
	}
}

// queueSnapshotRestore hands a snapshot's state machine image to the C apply
// queue, in order with the committed entries.  With wait set it waits for
// room as enqueueForApply does, and returns false only if the node is shut
// down first; without it, it tries once.
//
// A snapshot with no data was written before snapshots carried the state
// machine.  It holds nothing to restore, and the store is left as it is
// rather than emptied.
func queueSnapshotRestore(snap raftpb.Snapshot, wait bool) bool {
	index := snap.Metadata.Index
	if len(snap.Data) == 0 {
		logWarning("raft snapshot at index %d carries no state machine data "+
			"(it was written by an older release); the key/value store is "+
			"left as it is", index)
		return true
	}

	// The worker frees the copy once it has restored from it.
	data := C.CBytes(snap.Data)
	for {
		rc := C.pgraft_enqueue_snapshot_restore_from_go(C.ulonglong(index),
			(*C.char)(data), C.ulong(len(snap.Data)))
		if int(rc) == applyEnqueued {
			logInfo("queued the restore of the state machine from the snapshot "+
				"at index %d (%d bytes)", index, len(snap.Data))
			clientWriter.snapshotInstalled(snap.Metadata.Term)
			clientQueue.entryQueued(index)
			return true
		}
		if !wait {
			C.free(data)
			return false
		}
		select {
		case <-raftCtx.Done():
			C.free(data)
			return false
		case <-stopChan:
			C.free(data)
			return false
		case <-time.After(applyRetryDelay):
		}
	}
}

// enqueuePosition tells the worker, through the apply queue, that the entry
// at index has nothing to apply to the store, so that the store's position in
// the log moves past it once everything before it has been applied.  Like
// enqueueForApply it waits for room, and returns false only if the node is
// shut down first.
func enqueuePosition(index uint64) bool {
	for int(C.pgraft_enqueue_position_from_go(C.ulonglong(index))) != applyEnqueued {
		select {
		case <-raftCtx.Done():
			return false
		case <-stopChan:
			return false
		case <-time.After(applyRetryDelay):
		}
	}
	clientQueue.entryQueued(index)
	return true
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

	// Before the queue: the worker, which empties it, may be a waiter.
	failReplaced(entry.Term, entry.Index)

	// A client's write that ended up under another leader than it was meant
	// for is skipped; see client_write.go.
	skip, awaited := clientWriter.committed(entry.Term, entry.Data)

	// Process different entry types
	switch entry.Type {
	case raftpb.EntryNormal:
		// Apply to PostgreSQL on ALL nodes (leader + followers)
		if len(entry.Data) == 0 || skip {
			if !enqueuePosition(entry.Index) {
				return false
			}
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
		clientQueue.entryQueued(entry.Index)
		if awaited || clientsWatching.Load() {
			clientQueue.wake()
		}
		notifyWaiter(dataWaiters, string(entry.Data), nil)
		debugLog("committed entry %d (%d bytes) enqueued for application",
			entry.Index, len(entry.Data))

	case raftpb.EntryConfChange:
		// Apply configuration change
		var cc raftpb.ConfChange
		if err := cc.Unmarshal(entry.Data); err != nil {
			logError("failed to unmarshal ConfChange: %v", err)
			return enqueuePosition(entry.Index)
		}
		err := applyConfChange(entry.Index, cc)
		lastConfIndex.Store(entry.Index)
		atomic.StoreUint64(&appliedIndex, entry.Index)
		// Before the queue: the worker, which empties it, may be the waiter.
		notifyWaiter(confWaiters, confWaitKey(cc.Type, cc.NodeID), err)
		return enqueuePosition(entry.Index)

	case raftpb.EntryConfChangeV2:
		// Apply configuration change v2
		var cc raftpb.ConfChangeV2
		if err := cc.Unmarshal(entry.Data); err != nil {
			logError("failed to unmarshal ConfChangeV2: %v", err)
			return enqueuePosition(entry.Index)
		}
		applyConfChangeV2(entry.Index, cc)
		lastConfIndex.Store(entry.Index)
		atomic.StoreUint64(&appliedIndex, entry.Index)
		return enqueuePosition(entry.Index)
	}
	return true
}

// skipConfChange returns an error if the committed configuration change at
// index has to be passed over, because raft cannot apply it and would panic.
// The entry stays in the log, so the node would fail again at every start.
//
// This is decided here, from the configuration raft holds at this point of the
// log, and not when the change is proposed: the log may already hold such a
// change.  Every node, and a node that replays the log, thus passes over the
// same entries.  raft must not be told of a change that is not applied, and
// needs no telling.
func skipConfChange(index uint64, cc raftpb.ConfChangeV2) error {
	st := raftNode.Status()
	if st.ID == raft.None {
		return nil // the node has been stopped, and applies nothing
	}
	err := acceptConfChange(st.Config, cc)
	if err != nil {
		logWarning("passing over the configuration change at index %d (%s): %v",
			index, raftpb.ConfChangesToString(cc.Changes), err)
	}
	return err
}

// applyConfChange applies a committed configuration change.  It returns an
// error if the change was passed over; see skipConfChange.
func applyConfChange(index uint64, cc raftpb.ConfChange) error {
	logInfo("applying configuration change: %s node %d", cc.Type.String(), cc.NodeID)

	if raftNode == nil {
		logError("Raft node is nil, cannot apply ConfChange")
		return errStopped
	}
	if err := skipConfChange(index, cc.AsV2()); err != nil {
		return err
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
	return nil
}

// Apply configuration change v2
func applyConfChangeV2(index uint64, cc raftpb.ConfChangeV2) {
	logInfo("applying configuration change with %d steps", len(cc.Changes))

	if raftNode == nil {
		logError("Raft node is nil, cannot apply ConfChangeV2")
		return
	}
	if skipConfChange(index, cc) != nil {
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

// adoptSnapshotMembership brings the transport and the saved member addresses
// in line with the configuration of a snapshot, cur, as a configuration
// change would have.  prev is the membership this node had until then.  Voters
// and learners are treated alike: both have a connection and an address.
//
// A snapshot carries member IDs but no addresses.  A member it adds that this
// node has not heard of gets the address pgraft.initial_cluster gives that
// ID, if any; otherwise it has none until a later change names it.
func adoptSnapshotMembership(prev, cur raftpb.ConfState) {
	initialClusterMutex.RLock()
	initial := append([]clusterMember(nil), initialClusterMembers...)
	initialClusterMutex.RUnlock()

	nodesMutex.Lock()
	if nodes == nil {
		nodes = make(map[uint64]string)
	}
	for id := range confMembers(cur) {
		if _, ok := nodes[id]; ok {
			continue
		}
		if addr := memberAddress(initial, id); addr != "" {
			nodes[id] = addr
			logInfo("node %d, a member since the snapshot, is at %s", id, nodes[id])
		} else {
			logWarning("the snapshot has member %d, whose address is not known; "+
				"add it to pgraft.initial_cluster on this node", id)
		}
	}
	nodesMutex.Unlock()

	updateTransportMembership(prev, cur)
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

// Node identity.
//
// A node's raft state belongs to one member of one cluster, and the files in
// the data directory are named after the member's ID.  The ID comes from the
// member's name, or from the name:id form of pgraft.initial_cluster, so the
// order of that list does not matter.  Clusters created by 2.0 numbered their
// members by position in the list instead, and that numbering is in their
// raft logs for good, so such a cluster keeps it: see resolveIdentity().
//
// The data directory records which cluster and member its state belongs to,
// and startup checks the record against the configuration.  Without the
// check a node whose ID has changed, or whose data directory was copied from
// another one (pg_basebackup copies a data directory inside PGDATA), would
// quietly find no state of its own and start afresh, voting again in terms
// it has already voted in.
const identityFile = "pgraft_identity.json"

// How the members that pgraft.initial_cluster gives no explicit ID are
// numbered.  A record written before the schemes existed has none, and its
// cluster numbered members by position.
const (
	schemeName     = "name"
	schemePosition = "position"
)

type nodeIdentity struct {
	Cluster  string `json:"cluster"`
	MemberID uint64 `json:"member_id"`
	Name     string `json:"name"`
	Scheme   string `json:"scheme,omitempty"`
	// Members holds the IDs of a cluster numbered by position, taken from
	// the list once and kept, so that the list can be reordered afterwards.
	Members map[string]uint64 `json:"members,omitempty"`
}

// byPosition reports whether the record belongs to a cluster whose members
// were numbered by their position in pgraft.initial_cluster.
func (r *nodeIdentity) byPosition() bool {
	return r.Scheme == "" || r.Scheme == schemePosition
}

// Member IDs derived from a name are at or above derivedIDBase, which keeps
// them clear of the small IDs given explicitly or carried over from 2.0.
// maxMemberID is the largest ID the SQL interface can name.
const (
	derivedIDBase = uint64(1) << 30
	maxMemberID   = uint64(math.MaxInt32)
)

// derivedMemberID returns the ID a member takes from its name.  The SQL
// function pgraft.member_id() computes the same value.
func derivedMemberID(name string) uint64 {
	sum := sha256.Sum256([]byte("pgraft member\x00" + name))
	return derivedIDBase | uint64(binary.BigEndian.Uint32(sum[:4]))&(derivedIDBase-1)
}

// clusterFingerprint identifies the cluster token without storing it: the
// token is the key that authenticates the peers.
func clusterFingerprint(token string) string {
	sum := sha256.Sum256([]byte("pgraft cluster identity\x00" + token))
	return hex.EncodeToString(sum[:16])
}

// stateFileOwner returns the member ID that a raft state file in the data
// directory belongs to, or false if the file is not one.
func stateFileOwner(name string) (uint64, bool) {
	var rest string
	switch {
	case !strings.HasPrefix(name, "node_"):
		return 0, false
	case strings.HasSuffix(name, ".wal"):
		rest = strings.TrimSuffix(name, ".wal")
	case strings.HasSuffix(name, "_state.json"):
		rest = strings.TrimSuffix(name, "_state.json")
	case strings.HasSuffix(name, "_state.json.migrated"):
		rest = strings.TrimSuffix(name, "_state.json.migrated")
	case strings.HasSuffix(name, "_members.json"):
		rest = strings.TrimSuffix(name, "_members.json")
	default:
		return 0, false
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(rest, "node_"), 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

// checkDataDirPath refuses a data directory that is not set or is relative.
// A relative path would be taken from the server's working directory, which
// is the PostgreSQL data directory.
func checkDataDirPath(dataDir string) error {
	if dataDir == "" || dataDir == "(null)" {
		return fmt.Errorf("pgraft.data_dir is not set")
	}
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("pgraft.data_dir %q is not an absolute path", dataDir)
	}
	return nil
}

// readIdentity returns the identity recorded in the data directory and the
// owners of the raft state files found there.  The record is nil if there is
// none, which is also the case when the directory does not exist yet.
func readIdentity(dataDir string) (*nodeIdentity, map[uint64]string, error) {
	entries, err := os.ReadDir(dataDir)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	owners := make(map[uint64]string)
	for _, e := range entries {
		if owner, ok := stateFileOwner(e.Name()); ok {
			if _, seen := owners[owner]; !seen {
				owners[owner] = filepath.Join(dataDir, e.Name())
			}
		}
	}

	path := filepath.Join(dataDir, identityFile)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, owners, nil
	}
	if err != nil {
		return nil, nil, err
	}
	recorded := &nodeIdentity{}
	if err := json.Unmarshal(data, recorded); err != nil || recorded.MemberID == 0 {
		return nil, nil, fmt.Errorf("%s is damaged; it records which member the raft state "+
			"in %s belongs to", path, dataDir)
	}
	if !recorded.byPosition() && recorded.Scheme != schemeName {
		return nil, nil, fmt.Errorf("%s names the member ID scheme %q, which this release "+
			"does not know", path, recorded.Scheme)
	}
	return recorded, owners, nil
}

// resolveIdentity works out the ID of this node and of every member that
// pgraft.initial_cluster lists, and refuses a data directory whose raft state
// belongs to another member or another cluster.  It returns the members with
// their IDs filled in, this node's ID, and the record to write, which is nil
// when the one in the data directory is current.
//
// A member written name:id has that ID.  Any other member has the ID derived
// from its name, except in a cluster created by 2.0, which numbered members
// by position.  Such a cluster is recognized by its data directory: an
// identity record with no scheme, or raft state with no record that belongs
// to the member this node is by position.  Its members keep their IDs.  The
// first start with this release takes them from the list, which must still be
// in the order it had, and stores them in the record; from then on the order
// is free, and a member added to the list later is numbered by its name.
func resolveIdentity(dataDir, token, name string, members []clusterMember) ([]clusterMember, uint64, *nodeIdentity, error) {
	self := -1
	seen := make(map[string]bool)
	for i, m := range members {
		if seen[m.name] {
			return nil, 0, nil, fmt.Errorf("pgraft.initial_cluster lists the member %q twice", m.name)
		}
		seen[m.name] = true
		if m.id > maxMemberID {
			return nil, 0, nil, fmt.Errorf("pgraft.initial_cluster gives %q the member ID %d, "+
				"which is above the maximum of %d", m.name, m.id, maxMemberID)
		}
		if m.name == name {
			self = i
		}
	}
	if self < 0 {
		return nil, 0, nil, fmt.Errorf("this node's name, %q (pgraft.name), is not in "+
			"pgraft.initial_cluster", name)
	}

	recorded, owners, err := readIdentity(dataDir)
	if err != nil {
		return nil, 0, nil, err
	}

	explicit := members[self].id
	position := uint64(self + 1)
	derived := derivedMemberID(name)
	configured := explicit
	if configured == 0 {
		configured = derived
	}

	var (
		id         uint64
		byPosition bool
		frozen     map[string]uint64
	)
	switch {
	case recorded != nil:
		if recorded.Cluster != clusterFingerprint(token) {
			return nil, 0, nil, fmt.Errorf("the raft state in %s belongs to a cluster with a "+
				"different pgraft.initial_cluster_token; if the token was changed on "+
				"purpose on every node, remove %s", dataDir, filepath.Join(dataDir, identityFile))
		}
		if recorded.Name != name {
			return nil, 0, nil, fmt.Errorf("the raft state in %s belongs to member %d (%q), not "+
				"to this node, %q; it was probably copied from another node, for "+
				"example with the PostgreSQL data directory, so remove it and add "+
				"this node back as a new member",
				dataDir, recorded.MemberID, recorded.Name, name)
		}
		id = recorded.MemberID
		byPosition = recorded.byPosition()
		frozen = recorded.Members
		switch {
		case explicit != 0 && explicit != id:
			return nil, 0, nil, fmt.Errorf("this node, %q, was member %d when its raft state in "+
				"%s was written, but pgraft.initial_cluster now gives it the member "+
				"ID %d; a member's ID cannot change, so write it as %s:%d",
				name, id, dataDir, explicit, name, id)
		case explicit == 0 && !byPosition && id != derived:
			return nil, 0, nil, fmt.Errorf("this node, %q, was member %d when its raft state in "+
				"%s was written, but pgraft.initial_cluster no longer gives it that "+
				"ID, and the ID derived from its name is %d; a member's ID cannot "+
				"change, so write it as %s:%d",
				name, id, dataDir, derived, name, id)
		}

	case len(owners) > 0:
		// State with no record was written by a release that numbered
		// members by position, or the record was lost.
		switch {
		case explicit != 0:
			id = explicit
			byPosition = true
		case owners[position] != "":
			id = position
			byPosition = true
		case owners[derived] != "":
			id = derived
		default:
			var owner uint64
			for o := range owners {
				if owner == 0 || o < owner {
					owner = o
				}
			}
			return nil, 0, nil, fmt.Errorf("%s holds raft state of member %d, but this node, "+
				"%q, is member %d by its name and would be member %d by its position "+
				"in pgraft.initial_cluster; the directory was copied from another "+
				"node, or the list was reordered before the first start with this "+
				"release; if this node is member %d, write it as %s:%d",
				owners[owner], owner, name, derived, position, owner, name, owner)
		}

	default:
		id = configured
	}

	// Raft state of any other member must not be here.
	for owner, path := range owners {
		if owner != id {
			return nil, 0, nil, fmt.Errorf("%s holds raft state of member %d, but this node, "+
				"%q, is member %d; the directory was copied from another node, or "+
				"this node's member ID was changed in pgraft.initial_cluster",
				path, owner, name, id)
		}
	}

	// The first start of a cluster numbered by position takes the other
	// members' IDs from their positions.  This node's own position shows
	// whether the list still has the order those IDs came from.
	if byPosition && frozen == nil && id != position {
		for i, m := range members {
			if i != self && m.id == 0 {
				return nil, 0, nil, fmt.Errorf("this node, %q, is member %d by its raft state "+
					"in %s, but it is in position %d of pgraft.initial_cluster; this "+
					"cluster numbered its members by their position in the list, so "+
					"for the first start with this release restore the order the "+
					"list had, or give every member its ID in the form name:id; the "+
					"order is free afterwards", name, id, dataDir, position)
			}
		}
	}

	resolved := make([]clusterMember, len(members))
	names := make(map[uint64]string, len(members))
	for i, m := range members {
		switch {
		case i == self:
			m.id = id
		case m.id != 0:
		case !byPosition:
			m.id = derivedMemberID(m.name)
		case frozen == nil:
			m.id = uint64(i + 1)
		case frozen[m.name] != 0:
			m.id = frozen[m.name]
		default:
			m.id = derivedMemberID(m.name)
		}
		if other, ok := names[m.id]; ok {
			return nil, 0, nil, fmt.Errorf("pgraft.initial_cluster gives the members %q and %q "+
				"the same ID, %d; give one of them another ID in the form name:id, "+
				"the same on every node", other, m.name, m.id)
		}
		names[m.id] = m.name
		resolved[i] = m
	}

	// A record is written when there is none, and when one from before the
	// schemes existed has yet to store the members' IDs.
	if recorded != nil && (!byPosition || frozen != nil) {
		return resolved, id, nil, nil
	}
	record := &nodeIdentity{
		Cluster:  clusterFingerprint(token),
		MemberID: id,
		Name:     name,
		Scheme:   schemeName,
	}
	if byPosition {
		record.Scheme = schemePosition
		record.Members = make(map[string]uint64, len(resolved))
		for _, m := range resolved {
			record.Members[m.name] = m.id
		}
	}
	return resolved, id, record, nil
}

// recordIdentity writes the identity record into the data directory.
func recordIdentity(dataDir string, record *nodeIdentity) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, identityFile)
	tmp := path + ".tmp"
	if err := writeFileSync(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// checkMemberAddresses compares the member IDs worked out for
// pgraft.initial_cluster with the membership stored by earlier configuration
// changes, and reports a member that the two place under different IDs.  The
// stored membership is what this node uses, so a difference is not fatal
// here; the member itself refuses to start if its own ID has changed.
func checkMemberAddresses(members []clusterMember, saved map[uint64]string) {
	for _, member := range members {
		for id, addr := range saved {
			if addr == member.addr && id != member.id {
				logWarning("pgraft.initial_cluster makes %q (%s) member %d, but the "+
					"stored membership has it as member %d; write it as %s:%d",
					member.name, member.addr, member.id, id, member.name, id)
			}
		}
	}
}

// Disaster recovery.
//
// A cluster that has lost a majority of its members for good can never
// commit again, and so can never change its own membership either.  With
// pgraft.force_new_cluster a surviving node rewrites its own log at startup
// so that it is the only member: it appends one configuration change per
// other member, removing it, and marks the whole log committed.  raft then
// starts as usual, applies those changes, and the node elects itself.  The
// other members are added back afterwards as new members.
//
// The whole log is kept, not only the part known to be committed.  An entry
// beyond the commit index may have been committed by the lost leader and
// acknowledged to a client before this node heard of it, and dropping it
// would lose a committed write.  Keeping an entry that was never committed
// is what any newly elected leader does with its own log.
//
// This is unsafe if another member is still alive: it keeps the old
// membership, and with a second one it can form a majority and commit
// entries this node never sees.  So the recovery is refused while anything
// answers at another member's address, and it is carried out once: a record
// of it is left in the data directory, and while the record is there the
// setting is ignored.  Starting with the setting off removes the record.
const recoveryFile = "pgraft_recovery.json"

type recoveryRecord struct {
	Time    string   `json:"time"`
	Term    uint64   `json:"term"`
	Index   uint64   `json:"index"`
	Removed []uint64 `json:"removed"`
}

// otherMemberAddresses returns the address of every member but this one that
// the stored membership or pgraft.initial_cluster knows of.
func otherMemberAddresses(self uint64, members []clusterMember) map[string]string {
	var own string
	addrs := make(map[string]string)

	nodesMutex.RLock()
	own = nodes[self]
	for id, addr := range nodes {
		if id != self {
			addrs[addr] = fmt.Sprintf("member %d", id)
		}
	}
	nodesMutex.RUnlock()

	for _, member := range members {
		if member.id == self {
			if own == "" {
				own = member.addr
			}
			continue
		}
		if _, ok := addrs[member.addr]; !ok {
			addrs[member.addr] = fmt.Sprintf("%q", member.name)
		}
	}
	delete(addrs, own)
	return addrs
}

// reachableMembers returns a description of every address that accepts a
// connection.  Only a connection is attempted, with no handshake: whatever
// answers at a member's address is taken to be that member, because wrongly
// deciding that a member is gone is the mistake that splits the cluster.
func reachableMembers(addrs map[string]string) []string {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		found []string
	)

	for addr, who := range addrs {
		wg.Add(1)
		go func(addr, who string) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", addr, peerDialTimeout)
			if err != nil {
				return
			}
			conn.Close()
			mu.Lock()
			found = append(found, fmt.Sprintf("%s at %s", who, addr))
			mu.Unlock()
		}(addr, who)
	}
	wg.Wait()
	sort.Strings(found)
	return found
}

// confStateOfLog returns the configuration that the stored snapshot gives,
// and the one that results from applying every configuration change in the
// log after it.
func confStateOfLog(st *PersistentStorage) (base, final raftpb.ConfState, err error) {
	snap, err := st.Snapshot()
	if err != nil {
		return base, final, err
	}
	base = snap.Metadata.ConfState

	first, err := st.FirstIndex()
	if err != nil {
		return base, final, err
	}
	last, err := st.LastIndex()
	if err != nil {
		return base, final, err
	}

	trk := tracker.MakeProgressTracker(1, 0)
	cfg, prs, err := confchange.Restore(confchange.Changer{Tracker: trk, LastIndex: last}, base)
	if err != nil {
		return base, final, fmt.Errorf("the stored configuration is not valid: %v", err)
	}
	trk.Config, trk.Progress = cfg, prs

	if first <= snap.Metadata.Index {
		first = snap.Metadata.Index + 1
	}
	if first <= last {
		entries, err := st.Entries(first, last+1, math.MaxUint64)
		if err != nil {
			return base, final, err
		}
		for _, e := range entries {
			var cc raftpb.ConfChangeV2
			switch e.Type {
			case raftpb.EntryConfChange:
				var v1 raftpb.ConfChange
				if err := v1.Unmarshal(e.Data); err != nil {
					return base, final, fmt.Errorf("configuration change at index %d is damaged: %v", e.Index, err)
				}
				cc = v1.AsV2()
			case raftpb.EntryConfChangeV2:
				if err := cc.Unmarshal(e.Data); err != nil {
					return base, final, fmt.Errorf("configuration change at index %d is damaged: %v", e.Index, err)
				}
			default:
				continue
			}

			// A change that raft cannot apply is passed over, as it is
			// when the log is applied; see skipConfChange.
			cfg, prs, err := changeConf(trk, last, cc)
			if err != nil {
				logWarning("passing over the configuration change at index %d (%s): %v",
					e.Index, raftpb.ConfChangesToString(cc.Changes), err)
				continue
			}
			trk.Config, trk.Progress = cfg, prs
		}
	}
	return base, trk.ConfState(), nil
}

// forceSingleMember rewrites the log so that this node becomes the only
// member, and returns the members it removes.  It returns none, and changes
// nothing, when the node already is the only member.
func forceSingleMember(st *PersistentStorage, self uint64) ([]uint64, raftpb.HardState, error) {
	hs, _, err := st.InitialState()
	if err != nil {
		return nil, hs, err
	}
	last, err := st.LastIndex()
	if err != nil {
		return nil, hs, err
	}
	if hs.Term == 0 || last == 0 {
		return nil, hs, errors.New("this node holds no raft state to recover a cluster from")
	}

	base, final, err := confStateOfLog(st)
	if err != nil {
		return nil, hs, err
	}
	if len(final.VotersOutgoing) > 0 {
		return nil, hs, errors.New("the log ends in the middle of a joint configuration " +
			"change, which this recovery cannot undo")
	}
	if !slices.Contains(final.Voters, self) {
		return nil, hs, fmt.Errorf("this node, member %d, is not a voting member of the "+
			"cluster in its own log (voters %v), so a cluster cannot be recovered from it",
			self, final.Voters)
	}

	// Members of the snapshot's configuration are removed as well, in case
	// raft restarts from that configuration; removing a node that is not
	// a member changes nothing.
	others := confMembers(final)
	for id := range confMembers(base) {
		others[id] = true
	}
	delete(others, self)
	if len(others) == 0 {
		return nil, hs, nil
	}
	removed := make([]uint64, 0, len(others))
	for id := range others {
		removed = append(removed, id)
	}
	slices.Sort(removed)

	entries := make([]raftpb.Entry, 0, len(removed))
	for i, id := range removed {
		cc := raftpb.ConfChange{Type: raftpb.ConfChangeRemoveNode, NodeID: id}
		data, err := cc.Marshal()
		if err != nil {
			return nil, hs, err
		}
		entries = append(entries, raftpb.Entry{
			Type:  raftpb.EntryConfChange,
			Term:  hs.Term,
			Index: last + uint64(i) + 1,
			Data:  data,
		})
	}

	// One write makes the entries and the commit index durable together.
	hs.Commit = last + uint64(len(entries))
	if err := st.SaveReady(raftpb.Snapshot{}, entries, hs); err != nil {
		return nil, hs, err
	}
	return removed, hs, nil
}

// recoverCluster carries out pgraft.force_new_cluster, once.  others holds
// the addresses of the other members, which must not answer.
func recoverCluster(st *PersistentStorage, self uint64, requested bool, others map[string]string) error {
	path := filepath.Join(st.dataDir, recoveryFile)
	data, err := os.ReadFile(path)
	done := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	if !requested {
		if done {
			// The setting has been turned off, so it can be used again.
			if err := os.Remove(path); err != nil {
				return err
			}
			if err := syncDir(st.dataDir); err != nil {
				return err
			}
			logInfo("pgraft.force_new_cluster is off again; removed %s", path)
		}
		return nil
	}

	if done {
		var rec recoveryRecord
		_ = json.Unmarshal(data, &rec)
		logWarning("pgraft.force_new_cluster is still on, but this node already "+
			"recovered the cluster at %s (members removed: %v), so the setting is "+
			"ignored; remove it from the configuration", rec.Time, rec.Removed)
		return nil
	}

	logWarning("pgraft.force_new_cluster is on: this node is about to make itself " +
		"the only member of the cluster and to drop every other member")

	if found := reachableMembers(others); len(found) > 0 {
		return fmt.Errorf("pgraft.force_new_cluster refused: %s still answers; the "+
			"recovery is only for a cluster whose other members are lost for good, so "+
			"stop every other member and make sure that it is never started again with "+
			"its old raft state, or turn the setting off", strings.Join(found, ", "))
	}

	removed, hs, err := forceSingleMember(st, self)
	if err != nil {
		return fmt.Errorf("pgraft.force_new_cluster failed: %v", err)
	}

	rec, err := json.Marshal(recoveryRecord{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Term:    hs.Term,
		Index:   hs.Commit,
		Removed: removed,
	})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeFileSync(tmp, rec, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if err := syncDir(st.dataDir); err != nil {
		return err
	}

	if len(removed) == 0 {
		logWarning("pgraft.force_new_cluster: this node already is the only member, " +
			"so nothing was changed; remove the setting from the configuration")
		return nil
	}
	logWarning("pgraft.force_new_cluster: this node, member %d, is now the only member "+
		"of the cluster; members %v were removed and the log is committed up to index "+
		"%d.  The removed members must never be started again with their old raft "+
		"state.  Add them back as new members with pgraft.add_node(), and remove "+
		"pgraft.force_new_cluster from the configuration", self, removed, hs.Commit)
	return nil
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
	conn, err := securePeerAccept(peerTLSConfig, conn)
	var id uint64
	if err == nil {
		id, err = acceptHandshake(conn)
	}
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

// Peer TLS.
//
// With a certificate and key configured, every peer connection this node
// dials or accepts is TLS, and the token handshake below runs inside it.
// TLS is all or nothing for a node: there is no fallback to plain text, so a
// cluster in which only some nodes have it does not connect.  Each side says
// so in its log instead of reporting a garbled handshake:
//
//   - A TLS acceptor that is sent a plain-text hello answers with
//     peerTLSRequired in place of the handshake reply.
//   - A plain-text acceptor that is sent a TLS ClientHello answers with
//     peerNoTLS, which the dialer's TLS layer reports as not being TLS.
const (
	peerTLSRequired = "PGRF-TLS-REQUIRED"
	peerNoTLS       = "PGRF: this node does not use TLS\n"
)

// peerTLSSettings are the TLS settings after the peer_* aliases are resolved.
type peerTLSSettings struct {
	certFile       string
	keyFile        string
	clientCertFile string
	clientKeyFile  string
	caFile         string
	clientCertAuth bool
}

// peerTLS holds the configuration for accepted and for dialed connections.
type peerTLS struct {
	server *tls.Config
	client *tls.Config
}

// peerTLSConfig is nil when the peer transport is plain text.
var peerTLSConfig *peerTLS

func firstSet(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// loadPeerTLS builds the TLS configuration, or returns nil if none is asked
// for.  A setting that cannot take effect is an error rather than ignored:
// the operator who set it believes the traffic is protected.
func loadPeerTLS(s peerTLSSettings) (*peerTLS, error) {
	if s.certFile == "" && s.keyFile == "" {
		switch {
		case s.clientCertAuth:
			return nil, errors.New("pgraft.client_cert_auth is on, but pgraft.cert_file and pgraft.key_file are not set")
		case s.caFile != "":
			return nil, errors.New("pgraft.trusted_ca_file is set, but pgraft.cert_file and pgraft.key_file are not")
		case s.clientCertFile != "" || s.clientKeyFile != "":
			return nil, errors.New("pgraft.client_cert_file or pgraft.client_key_file is set, but pgraft.cert_file and pgraft.key_file are not")
		}
		return nil, nil
	}
	if s.certFile == "" || s.keyFile == "" {
		return nil, errors.New("pgraft.cert_file and pgraft.key_file must be set together")
	}
	if (s.clientCertFile == "") != (s.clientKeyFile == "") {
		return nil, errors.New("pgraft.client_cert_file and pgraft.client_key_file must be set together")
	}
	if s.clientCertAuth && s.caFile == "" {
		return nil, errors.New("pgraft.client_cert_auth is on, but pgraft.trusted_ca_file is not set")
	}

	cert, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
	if err != nil {
		return nil, fmt.Errorf("cannot load the certificate %s and key %s: %v", s.certFile, s.keyFile, err)
	}

	// Outgoing connections present the listener's certificate unless a
	// separate one is given.
	clientCert := cert
	if s.clientCertFile != "" {
		clientCert, err = tls.LoadX509KeyPair(s.clientCertFile, s.clientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("cannot load the client certificate %s and key %s: %v",
				s.clientCertFile, s.clientKeyFile, err)
		}
	}

	// With no CA file the dialer checks the peer's certificate against the
	// system's certificate authorities.
	var pool *x509.CertPool
	if s.caFile != "" {
		if pool, err = loadCAFile(s.caFile); err != nil {
			return nil, err
		}
	}

	// Every peer runs this code, so there is no older client to allow for.
	server := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}
	if s.clientCertAuth {
		server.ClientAuth = tls.RequireAndVerifyClientCert
		server.ClientCAs = pool
	}
	client := &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS13,
	}
	return &peerTLS{server: server, client: client}, nil
}

// loadCAFile reads a PEM file of certificate authorities.
func loadCAFile(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read the CA file: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate found in the CA file %s", path)
	}
	return pool, nil
}

// securePeerDial runs the client side of TLS on a connection dialed to
// peerAddr, checking the peer's certificate against the host in the address.
// Without TLS it returns conn as it is.
func securePeerDial(t *peerTLS, conn net.Conn, peerAddr string) (net.Conn, error) {
	if t == nil {
		return conn, nil
	}
	host, _, err := net.SplitHostPort(peerAddr)
	if err != nil {
		return nil, err
	}
	cfg := t.client.Clone()
	cfg.ServerName = host

	secured := tls.Client(conn, cfg)
	if err := secured.Handshake(); err != nil {
		var notTLS tls.RecordHeaderError
		if errors.As(err, &notTLS) {
			return nil, errors.New("the peer does not use TLS, but this node does " +
				"(pgraft.cert_file and pgraft.key_file are set here but not there)")
		}
		return nil, fmt.Errorf("TLS handshake failed: %w", err)
	}
	return secured, nil
}

// securePeerAccept runs the server side of TLS on an accepted connection.
// Without TLS it returns conn as it is.
func securePeerAccept(t *peerTLS, conn net.Conn) (net.Conn, error) {
	if t == nil {
		return conn, nil
	}
	secured := tls.Server(conn, t.server)
	if err := secured.Handshake(); err != nil {
		var notTLS tls.RecordHeaderError
		if errors.As(err, &notTLS) && string(notTLS.RecordHeader[:len(peerMagic)]) == peerMagic {
			reply := make([]byte, peerNonceSize+sha256.Size)
			copy(reply, peerTLSRequired)
			refusePeer(conn, reply)
			return conn, errors.New("the peer connected without TLS, which this node requires " +
				"(pgraft.cert_file and pgraft.key_file are set here but not there)")
		}
		return conn, fmt.Errorf("TLS handshake failed: %w", err)
	}
	return secured, nil
}

// looksLikeTLS says whether the first bytes a peer sent are the start of a
// TLS handshake record.
func looksLikeTLS(b []byte) bool {
	return len(b) >= 2 && b[0] == 0x16 && b[1] == 0x03
}

// refusePeer tells a peer why it is being turned away.  Closing a socket
// with unread input resets the connection, which can discard the notice
// before the peer reads it, so the rest of what the peer sent is read off
// first; the caller closes the connection.
func refusePeer(conn net.Conn, notice []byte) {
	conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(notice); err != nil {
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.CloseWrite()
	}
	io.Copy(io.Discard, io.LimitReader(conn, 1<<16))
}

// Peer authentication.
//
// Every connection starts with a challenge-response handshake keyed by
// pgraft.initial_cluster_token, in which each side proves that it knows the
// token without sending it:
//
//	dialer   -> acceptor  magic, dialer ID, dialer nonce, dialer versions
//	acceptor -> dialer    acceptor nonce, acceptor versions,
//	                      HMAC("accept", ids, nonces, versions)
//	dialer   -> acceptor  HMAC("dial", ids, nonces, versions)
//
// The MACs cover both node IDs and both nonces, so a handshake cannot be
// replayed, and the dialer also checks that it reached the node it meant to.
// Once a connection is authenticated, every message on it must come from
// the authenticated peer and be addressed to this node.
//
// The versions are the range of cluster versions each side supports and the
// one it runs at (features.go).  The MACs cover them as they were sent, so
// nobody on the way can make a member look older than it is.  Each side checks
// them only when the other one is authenticated, and both then come to the
// same result.  To raft a peer that is refused is a node that cannot be
// reached, which costs availability at worst.
//
// The magic is followed by the version of the handshake itself.  Releases 2.x
// have version 1 and announce nothing.  They would drop the raft entries they
// do not know and could not load a snapshot of this release, so their stores
// would silently fall behind.  Neither side therefore accepts the other.  A
// release that shares more than this one raises the cluster version; the
// version here has to stay, or the two could not even say what they support.
const (
	peerMagic      = "PGRF"
	peerProtoVer   = 2
	peerProtoVer2x = 1
	peerNonceSize  = 16

	peerUpgradeHint = "it cannot be in one cluster with this release. " +
		"Stop it, install this release there and start it again"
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

// peerMAC covers the announcements with their lengths.
func peerMAC(role string, dialer, acceptor uint64, dialerNonce, acceptorNonce []byte, announcements ...[]byte) []byte {
	mac := hmac.New(sha256.New, peerAuthKey)
	mac.Write([]byte(role))
	var ids [16]byte
	binary.BigEndian.PutUint64(ids[:8], dialer)
	binary.BigEndian.PutUint64(ids[8:], acceptor)
	mac.Write(ids[:])
	mac.Write(dialerNonce)
	mac.Write(acceptorNonce)
	for _, a := range announcements {
		mac.Write(a)
	}
	return mac.Sum(nil)
}

// readAnnouncement reads the rest of an announcement of versions, given its
// length as it was sent, and returns all of it.
func readAnnouncement(conn net.Conn, length []byte) ([]byte, error) {
	n := binary.BigEndian.Uint16(length)
	if n > maxAnnouncementSize {
		return nil, fmt.Errorf("malformed announcement of versions (%d bytes)", n)
	}
	sent := append([]byte(nil), length...)
	sent = append(sent, make([]byte, n)...)
	_, err := io.ReadFull(conn, sent[len(length):])
	return sent, err
}

// admitPeer decides whether an authenticated peer can be in one cluster with
// this node, given the announcements of both as they were sent.
func admitPeer(peer uint64, ours versionRange, sent []byte) error {
	theirs, err := decodeVersions(sent[2:])
	if err != nil {
		return fmt.Errorf("node %d: %w", peer, err)
	}
	clientMembers.announced(peer, theirs)
	return checkVersions(ours, theirs, peer)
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

	versions := ownVersions()
	announced := versions.encode()
	hello := make([]byte, 0, len(peerMagic)+1+8+peerNonceSize+len(announced))
	hello = append(hello, peerMagic...)
	hello = append(hello, peerProtoVer)
	hello = binary.BigEndian.AppendUint64(hello, self)
	hello = append(hello, nonce...)
	hello = append(hello, announced...)
	if _, err := conn.Write(hello); err != nil {
		return err
	}

	// The start of the reply: a nonce and the length of the announcement.
	reply := make([]byte, peerNonceSize+2)
	if n, err := io.ReadFull(conn, reply); err != nil {
		if n == 0 && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)) {
			return fmt.Errorf("node %d closed the connection during the handshake; "+
				"its log says why. If it runs pgraft 2.x, %s", peer, peerUpgradeHint)
		}
		return err
	}
	if string(reply[:len(peerTLSRequired)]) == peerTLSRequired {
		return fmt.Errorf("node %d requires TLS, but this node does not use it "+
			"(pgraft.cert_file and pgraft.key_file are not set here)", peer)
	}
	theirNonce := reply[:peerNonceSize]
	theirs, err := readAnnouncement(conn, reply[peerNonceSize:])
	if err != nil {
		return err
	}
	theirMAC := make([]byte, sha256.Size)
	if _, err := io.ReadFull(conn, theirMAC); err != nil {
		return err
	}
	if !hmac.Equal(theirMAC, peerMAC("accept", self, peer, nonce, theirNonce, announced, theirs)) {
		return fmt.Errorf("node %d failed authentication (wrong node, or a different pgraft.initial_cluster_token)", peer)
	}

	// Also to a peer that is then refused, so that it can say why in its log.
	if _, err := conn.Write(peerMAC("dial", self, peer, nonce, theirNonce, announced, theirs)); err != nil {
		return err
	}
	return admitPeer(peer, versions, theirs)
}

// acceptHandshake authenticates an incoming connection and returns the ID of
// the peer on the other end.
func acceptHandshake(conn net.Conn) (uint64, error) {
	self := raftConfig.ID

	hello := make([]byte, len(peerMagic)+1+8+peerNonceSize)
	if _, err := io.ReadFull(conn, hello); err != nil {
		return 0, err
	}
	if _, secured := conn.(*tls.Conn); !secured && looksLikeTLS(hello) {
		refusePeer(conn, []byte(peerNoTLS))
		return 0, errors.New("the peer started a TLS handshake, but this node does not use TLS " +
			"(pgraft.cert_file and pgraft.key_file are not set here)")
	}
	if string(hello[:len(peerMagic)]) != peerMagic {
		return 0, errors.New("not a pgraft peer")
	}
	peer := binary.BigEndian.Uint64(hello[len(peerMagic)+1:])
	switch version := hello[len(peerMagic)]; {
	case version == peerProtoVer2x:
		return 0, fmt.Errorf("the peer, which says it is node %d, runs pgraft 2.x: %s", peer, peerUpgradeHint)
	case version != peerProtoVer:
		return 0, fmt.Errorf("the peer, which says it is node %d, speaks version %d of the peer protocol "+
			"and this node version %d: run the same release of pgraft on every node", peer, version, peerProtoVer)
	}
	theirNonce := hello[len(peerMagic)+1+8:]
	if peer == 0 || peer == self {
		return 0, fmt.Errorf("invalid node ID %d", peer)
	}
	length := make([]byte, 2)
	if _, err := io.ReadFull(conn, length); err != nil {
		return 0, err
	}
	theirs, err := readAnnouncement(conn, length)
	if err != nil {
		return 0, err
	}

	nonce, err := newNonce()
	if err != nil {
		return 0, err
	}
	versions := ownVersions()
	announced := versions.encode()
	reply := append(append([]byte(nil), nonce...), announced...)
	reply = append(reply, peerMAC("accept", peer, self, theirNonce, nonce, theirs, announced)...)
	if _, err := conn.Write(reply); err != nil {
		return 0, err
	}

	proof := make([]byte, sha256.Size)
	if _, err := io.ReadFull(conn, proof); err != nil {
		return 0, err
	}
	if !hmac.Equal(proof, peerMAC("dial", peer, self, theirNonce, nonce, theirs, announced)) {
		return 0, fmt.Errorf("peer claiming to be node %d failed authentication", peer)
	}
	return peer, admitPeer(peer, versions, theirs)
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
	snapshots := newSnapshotReceiver(nodeID, conn)
	defer func() {
		snapshots.close()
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
		data, err := readFrame(conn, int(msgLen))
		if err != nil {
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

		if !peerOrigins.receive(nodeID, conn, msg) {
			continue
		}

		// Not raft's: what the members tell each other for their clients.
		if msg.Type == peerClientMessage {
			if !snapshots.take(msg.Context) {
				receivePeerMessage(nodeID, msg.Context)
			}
			continue
		}

		debugLog("received %s from node %d (term %d)", msg.Type, nodeID, msg.Term)
		notePeerHeard(msg.From)
		clientMembers.heard(nodeID)

		select {
		case messageChan <- msg:
		default:
			logWarning("Message channel full, dropping message from node %d", nodeID)
		}
	}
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
	secured, err := securePeerDial(peerTLSConfig, conn, peerAddr)
	if err == nil {
		conn = secured
		err = dialHandshake(conn, nodeID)
	}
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
	connections[id] = &ManagedConnection{Conn: conn, Since: time.Now()}
	connMutex.Unlock()

	if old != nil && old.Conn != nil && old.Conn != conn {
		old.Conn.Close()
	}

	// The cluster version may have been raised since the handshake.
	dropOlderPeers(int(storedVersion.Load()))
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

// ============================================================================
// REPLICATION FUNCTIONS - Using etcd-io/raft patterns
// ============================================================================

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

// ============================================================================
// STATISTICS
// ============================================================================

// Counters since this library was loaded.  The background worker reads them
// through pgraft_go_get_stats and keeps the totals SQL shows, so nothing here
// is ever reset.
var (
	statProposals         atomic.Uint64
	statProposalsFailed   atomic.Uint64
	statEntriesCommitted  atomic.Uint64
	statLeaderChanges     atomic.Uint64
	statElections         atomic.Uint64
	statSnapshotsSent     atomic.Uint64
	statSnapshotsReceived atomic.Uint64
	statPeerSendFailures  atomic.Uint64
	statCommitsTimed      atomic.Uint64
	statCommitTimeUs      atomic.Uint64
)

// countProposal counts a proposal handed to raft, and whether raft took it.
func countProposal(err error) {
	statProposals.Add(1)
	if err != nil {
		statProposalsFailed.Add(1)
	}
}

// maxTimedEntries bounds the entries a leader is timing at once.  Past it
// the timings are dropped, not the entries: a leader that far from committing
// has a problem the latency total would not describe anyway.
const maxTimedEntries = 65536

// readyObserver derives counters from the Ready stream.  It is used only by
// the Ready loop, so it needs no lock.
type readyObserver struct {
	lead         uint64               // leader in the last SoftState
	state        raft.StateType       // role in the last SoftState
	campaignTerm uint64               // last term this node is known to have voted for itself in
	counted      uint64               // entries up to here were counted by an earlier run
	appended     map[uint64]time.Time // leader only: when each uncommitted entry was appended
}

var readyStats readyObserver

// start prepares the observer for a raft node starting from the given
// HardState.  A vote for itself already in it is an election of an earlier
// run, and must not be counted again when raft next reports the HardState.
func (o *readyObserver) start(hs raftpb.HardState) {
	*o = readyObserver{campaignTerm: hs.Term}
}

// restarted tells the observer that raft's node was replaced by one that
// starts as a follower.  The leader last seen is kept, so that hearing from
// the same leader again does not count as a change of leader.
func (o *readyObserver) restarted() {
	o.state = raft.StateFollower
	o.appended = nil
}

// observe counts what one Ready shows, for the node with the given ID.
func (o *readyObserver) observe(rd raft.Ready, self uint64, now time.Time) {
	if rd.SoftState != nil {
		if rd.SoftState.Lead != 0 && rd.SoftState.Lead != o.lead {
			statLeaderChanges.Add(1)
		}
		o.lead = rd.SoftState.Lead
		o.state = rd.SoftState.RaftState
	}

	// A node votes for itself only when it starts an election, and every
	// election is in a new term.  A pre-vote changes neither.
	if rd.HardState.Vote == self && rd.HardState.Term > o.campaignTerm {
		o.campaignTerm = rd.HardState.Term
		statElections.Add(1)
	}

	if !raft.IsEmptySnap(rd.Snapshot) {
		statSnapshotsReceived.Add(1)
	}

	// Commit time is taken on the leader, from appending an entry to its own
	// log until a quorum has it.  A follower appends an entry long after it
	// was proposed, so its figure would say little.
	if o.state != raft.StateLeader {
		o.appended = nil
	} else if len(rd.Entries) > 0 {
		if o.appended == nil || len(o.appended)+len(rd.Entries) > maxTimedEntries {
			o.appended = make(map[uint64]time.Time)
		}
		for i := range rd.Entries {
			o.appended[rd.Entries[i].Index] = now
		}
	}

	if n := len(rd.CommittedEntries); n > 0 {
		for i := range rd.CommittedEntries {
			if rd.CommittedEntries[i].Index > o.counted {
				statEntriesCommitted.Add(uint64(n - i))
				break
			}
		}
		if len(o.appended) > 0 {
			for i := range rd.CommittedEntries {
				index := rd.CommittedEntries[i].Index
				at, ok := o.appended[index]
				if !ok {
					continue
				}
				delete(o.appended, index)
				if d := now.Sub(at); d > 0 {
					statCommitTimeUs.Add(uint64(d / time.Microsecond))
				}
				statCommitsTimed.Add(1)
			}
		}
	}
}

// peerStat is how the leader sees one other member.
type peerStat struct {
	id            uint64
	match         uint64
	next          uint64
	state         tracker.StateType
	active        bool
	learner       bool
	lastContactMs int64 // -1 if no message has arrived from it
}

// collectPeerStats lists the other members from a leader's status, by ID.
// Only a leader tracks progress, so anyone else gets nothing.
func collectPeerStats(status raft.Status, now time.Time) []peerStat {
	if status.RaftState != raft.StateLeader {
		return nil
	}

	peers := make([]peerStat, 0, len(status.Progress))
	for id, pr := range status.Progress {
		if id == status.ID {
			continue
		}
		p := peerStat{
			id:            id,
			match:         pr.Match,
			next:          pr.Next,
			state:         pr.State,
			learner:       pr.IsLearner,
			lastContactMs: -1,
		}
		peerLastHeardMutex.RLock()
		last, ok := peerLastHeard[id]
		peerLastHeardMutex.RUnlock()
		if ok {
			p.lastContactMs = max(now.Sub(last).Milliseconds(), 0)
			p.active = now.Sub(last) <= activityWindow()
		}
		peers = append(peers, p)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].id < peers[j].id })
	return peers
}

// pgraft_go_get_stats fills in the counters and, on the leader, the progress
// of every other member.  It returns 0, or -1 if raft is not running.
//
//export pgraft_go_get_stats
func pgraft_go_get_stats(out *C.pgraft_go_stats) (rc C.int) {
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_get_stats: %v", r)
			rc = -1
		}
	}()

	if out == nil {
		return -1
	}
	node, ok := liveNode()
	if !ok {
		return -1
	}

	out.proposals = C.ulonglong(statProposals.Load())
	out.proposals_failed = C.ulonglong(statProposalsFailed.Load())
	out.entries_committed = C.ulonglong(statEntriesCommitted.Load())
	out.leader_changes = C.ulonglong(statLeaderChanges.Load())
	out.elections = C.ulonglong(statElections.Load())
	out.snapshots_sent = C.ulonglong(statSnapshotsSent.Load())
	out.snapshots_received = C.ulonglong(statSnapshotsReceived.Load())
	out.peer_send_failures = C.ulonglong(statPeerSendFailures.Load())
	out.commits_timed = C.ulonglong(statCommitsTimed.Load())
	out.commit_time_us = C.ulonglong(statCommitTimeUs.Load())
	out.messages = C.ulonglong(atomic.LoadInt64(&messagesProcessed))
	out.heartbeats_sent = C.ulonglong(atomic.LoadInt64(&heartbeatsSent))

	status := node.Status()
	out.is_leader = 0
	if status.RaftState == raft.StateLeader {
		out.is_leader = 1
	}
	out.last_index = 0
	if raftStorage != nil {
		if last, err := raftStorage.LastIndex(); err == nil {
			out.last_index = C.ulonglong(last)
		}
	}

	peers := collectPeerStats(status, time.Now())
	if len(peers) > C.PGRAFT_STATS_MAX_PEERS {
		peers = peers[:C.PGRAFT_STATS_MAX_PEERS]
	}
	out.num_peers = C.int(len(peers))
	for i, p := range peers {
		cp := &out.peers[i]
		cp.node_id = C.ulonglong(p.id)
		cp.match_index = C.ulonglong(p.match)
		cp.next_index = C.ulonglong(p.next)
		cp.last_contact_ms = C.longlong(p.lastContactMs)
		switch p.state {
		case tracker.StateReplicate:
			cp.state = C.PGRAFT_PEER_STATE_REPLICATE
		case tracker.StateSnapshot:
			cp.state = C.PGRAFT_PEER_STATE_SNAPSHOT
		default:
			cp.state = C.PGRAFT_PEER_STATE_PROBE
		}
		cp.active = 0
		if p.active {
			cp.active = 1
		}
		cp.is_learner = 0
		if p.learner {
			cp.is_learner = 1
		}
		info := clientMembers.get(p.id)
		cp.oldest_version = C.int(info.Oldest)
		cp.latest_version = C.int(info.API)
	}
	return 0
}

// snapshotThreshold is how many applied entries may accumulate past the last
// snapshot before we take a new one and compact the log behind it. Set from
// pgraft.snapshot_count at init and again when a reload changes it, so it is
// read and written atomically.
var snapshotThreshold uint64 = defaultSnapshotThreshold

const defaultSnapshotThreshold = 10000

// snapshotLastIndex is the index of the most recent snapshot we created.
var snapshotLastIndex uint64

// replayEnd is the index the key/value store was at when raft started.  raft
// may deliver entries up to it again.
var replayEnd uint64

// snapshotDue says whether a snapshot is to be taken at applied.  While
// entries up to replayEnd are delivered again the store is ahead of applied,
// so an image of it would not be the state at that index.
func snapshotDue(applied, lastSnapshot, threshold, replayEnd uint64) bool {
	return threshold != 0 && applied >= replayEnd && applied >= lastSnapshot+threshold
}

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

// Snapshots of the state machine are taken by the background worker, which
// applies entries asynchronously: when raft's appliedIndex reaches M, the
// key/value store may still be some way behind.  So a snapshot is not taken
// at appliedIndex directly.  Instead a request is put in the apply queue
// right behind entry M; the worker reaches it with exactly the entries up to
// M applied, serializes the store and hands the image back, and after the next
// Ready a checkpoint is started that turns it into a raft snapshot at M with
// the configuration as it was at M, and compacts the log behind it.
//
// snapshotRequestIndex is the index of the request outstanding, or 0, and
// snapshotRequestConf the configuration at that index.  Both are used only by
// the Ready-processing goroutine.
var (
	snapshotRequestIndex uint64
	snapshotRequestConf  raftpb.ConfState
	snapshotRequestTime  time.Time
)

// snapshotRequestTimeout is how long a member that needs a new snapshot waits
// for the worker's image before another one is asked for.  Without writes the
// count of applied entries never tells that a request has failed.
const snapshotRequestTimeout = 30 * time.Second

// snapshotWanted holds the members that raft had a snapshot for, in the Ready
// being processed, that does not list them.  Used only by the
// Ready-processing goroutine.  raft tries again at every heartbeat, so what
// is not acted on after one Ready comes back with a later one.
var snapshotWanted []uint64

// inConfState says whether member id is in cs, by the rule raft applies to a
// snapshot it receives.
func inConfState(cs raftpb.ConfState, id uint64) bool {
	// A member of LearnersNext is in VotersOutgoing as well.
	return slices.Contains(cs.Voters, id) || slices.Contains(cs.Learners, id) ||
		slices.Contains(cs.VotersOutgoing, id)
}

// memberSnapshotDue says whether a snapshot is to be taken at applied, however
// few entries have been applied since the last one, because the stored one
// does not list one of members.
func memberSnapshotDue(members []uint64, applied uint64) bool {
	if len(members) == 0 || applied < replayEnd || applied <= snapshotLastIndex {
		return false
	}
	stored, err := raftStorage.Snapshot()
	if err != nil {
		logError("cannot read the raft snapshot: %v", err)
		return false
	}
	current, ok := currentConfState()
	if !ok {
		return false
	}
	asked := snapshotRequestIndex != 0 &&
		time.Since(snapshotRequestTime) < snapshotRequestTimeout

	for _, id := range members {
		// A new snapshot does not help a member that is gone by now.
		if !inConfState(current, id) || inConfState(stored.Metadata.ConfState, id) {
			continue
		}
		if !asked || !inConfState(snapshotRequestConf, id) {
			return true
		}
	}
	return false
}

// maybeCompactLog starts to turn a state machine image the worker produced into
// a snapshot and to compact the log behind it, and asks for a new image once
// snapshotThreshold entries have been applied since the last snapshot, or a
// member needs a snapshot that lists it.
//
// Called only from processReady (the single Ready consumer), so it needs no
// locking of its own beyond what the storage provides.
func maybeCompactLog() {
	collectSnapshot()
	requestSnapshotIfDue()
}

// requestSnapshotIfDue asks the worker for an image of the state machine at
// the current applied index, if a snapshot is due or a member needs one.
func requestSnapshotIfDue() {
	applied := atomic.LoadUint64(&appliedIndex)

	threshold := atomic.LoadUint64(&snapshotThreshold)
	forMember := memberSnapshotDue(snapshotWanted, applied)
	snapshotWanted = nil
	if checkpointRunning || time.Now().Before(checkpointRetryAt) {
		return
	}
	if !forMember && !snapshotDue(applied, snapshotLastIndex, threshold, replayEnd) {
		return
	}

	// One request at a time.  One the worker has not answered by the time
	// another snapshotThreshold entries have been applied (it could not
	// allocate the image, say) is given up on, and a new one made.  So is
	// one that would not list a member that needs a snapshot.
	if !forMember && snapshotRequestIndex != 0 && applied < snapshotRequestIndex+threshold {
		return
	}

	confState, ok := currentConfState()
	if !ok {
		logWarning("skipping snapshot at index %d: no configuration known yet", applied)
		return
	}

	// The request must follow every entry up to applied in the queue, and
	// it does: processReady has queued them all by now.  If the queue is
	// full, ask again after the next Ready.
	if int(C.pgraft_enqueue_snapshot_take_from_go(C.ulonglong(applied))) != applyEnqueued {
		return
	}
	snapshotRequestIndex = applied
	snapshotRequestConf = confState
	snapshotRequestTime = time.Now()
	if forMember {
		logInfo("taking a new snapshot at index %d: the one at index %d does not list "+
			"a member that needs it", applied, snapshotLastIndex)
	}
	debugLog("asked for a state machine image at index %d", applied)
}

// collectSnapshot takes the state machine image the worker produced, if any,
// and starts to store it as a raft snapshot.
func collectSnapshot() {
	if checkpointRunning {
		return
	}

	var cIndex C.ulonglong
	var cLen C.ulong

	p := C.pgraft_take_snapshot_from_go(&cIndex, &cLen)
	if p == nil {
		return
	}
	index := uint64(cIndex)

	if index != snapshotRequestIndex {
		debugLog("discarding a state machine image at index %d, superseded", index)
		C.free(unsafe.Pointer(p))
		return
	}
	snapshotRequestIndex = 0

	// Keep a tail of pgraft.max_log_entries entries so a slightly lagging
	// follower can still be caught up with an append rather than a full
	// snapshot transfer.
	keepEntries := uint64(C.pgraft_log_keep_entries_from_go())

	startCheckpoint(raftCtx, index, snapshotRequestConf, keepEntries, func() []byte {
		defer C.free(unsafe.Pointer(p))
		return C.GoBytes(unsafe.Pointer(p), C.int(cLen))
	})
}

// A checkpoint of the raft log is written by a goroutine of its own, one at a
// time, because raft's heartbeats, entries and votes go through the Ready loop
// and must not wait for a write of the whole store.  See checkpoint() for how
// the log stays complete meanwhile.
//
// checkpointRunning and checkpointRetryAt are used only by the Ready loop.
var (
	checkpointRunning bool
	checkpointRetryAt time.Time // after a failure no snapshot is taken until then
	checkpointDone    = make(chan checkpointResult, 1)
)

// checkpointRetryDelay is how long a failed checkpoint is not tried again.  It
// takes up to the size of the store on a disk that may just be full.
const checkpointRetryDelay = 30 * time.Second

type checkpointResult struct {
	index     uint64
	compacted uint64 // the log was compacted up to here; 0 if it was not
	size      int
	err       error
}

// startCheckpoint stores what image returns as the raft snapshot at index and
// compacts the log up to keep entries behind it.  The Ready loop calls it, and
// receives the result on checkpointDone.
func startCheckpoint(ctx context.Context, index uint64, conf raftpb.ConfState, keep uint64, image func() []byte) {
	checkpointRunning = true
	storage := raftStorage
	runGoroutine(func() {
		data := image()
		compactTo, _ := compactionIndex(index, keep)
		_, err := storage.checkpoint(ctx, &raftpb.Snapshot{Data: data,
			Metadata: raftpb.SnapshotMetadata{Index: index, ConfState: conf}}, compactTo)
		checkpointDone <- checkpointResult{index: index, compacted: compactTo, size: len(data), err: err}
	})
}

// finishCheckpoint takes note of how a checkpoint ended.
func finishCheckpoint(r checkpointResult) {
	checkpointRunning = false
	if r.err != nil {
		// A newer snapshot, received from the leader, is already in place.
		if r.err == raft.ErrSnapOutOfDate || stopping() {
			return
		}
		checkpointRetryAt = time.Now().Add(checkpointRetryDelay)
		logError("failed to store the snapshot at index %d, not trying again for %v: %v",
			r.index, checkpointRetryDelay, r.err)
		return
	}

	// A snapshot from the leader may have been stored since.
	snapshotLastIndex = max(snapshotLastIndex, r.index)

	replicationState.replicationMutex.Lock()
	replicationState.lastSnapshotIndex = r.index
	replicationState.replicationMutex.Unlock()

	if r.compacted > 0 {
		logInfo("snapshotted at index %d (%d bytes of state) and compacted log to %d",
			r.index, r.size, r.compacted)
	} else {
		logInfo("snapshotted at index %d (%d bytes of state)", r.index, r.size)
	}
}

// compactionIndex is the index to compact the log up to after a snapshot at
// snapIndex, when keep entries are to stay behind the snapshot.  It reports
// false when the log does not reach back that far and nothing is compacted.
func compactionIndex(snapIndex, keep uint64) (uint64, bool) {
	if snapIndex <= keep {
		return 0, false
	}
	return snapIndex - keep, true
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
//
// The stored snapshot may be older than the change that added the member it
// is for.  A member ignores a snapshot that does not list it, and would be
// sent the same one again and again, so such a snapshot is not sent: raft is
// told that it failed, and a new one is taken.
//
// A member that can take a snapshot in chunks is sent it by a goroutine, which
// tells raft how that went.  One that has only just connected may not have
// said yet that it can: raft is told to try again.  Any other member gets the
// snapshot as one message.
func deliverMessage(msg raftpb.Message) {
	if msg.Type == raftpb.MsgSnap && !inConfState(msg.Snapshot.Metadata.ConfState, msg.To) {
		debugLog("not sending the snapshot at index %d to node %d, which it does not list",
			msg.Snapshot.Metadata.Index, msg.To)
		snapshotWanted = append(snapshotWanted, msg.To)
		raftNode.ReportSnapshot(msg.To, raft.SnapshotFailure)
		return
	}

	var err error
	if msg.Type == raftpb.MsgSnap && memberSupports(msg.To, featureSnapshotChunks) {
		if err = snapshotSends.start(raftCtx, msg); err == nil {
			return
		}
	} else if msg.Type == raftpb.MsgSnap && awaitsAnnouncement(msg.To, time.Now()) {
		raftNode.ReportSnapshot(msg.To, raft.SnapshotFailure)
		return
	} else {
		err = sendMessage(msg)
	}

	if msg.To == raftConfig.ID {
		return
	}
	if err != nil {
		statPeerSendFailures.Add(1)
		debugLog("cannot send %s to node %d: %v", msg.Type, msg.To, err)
		raftNode.ReportUnreachable(msg.To)
	}
	if msg.Type == raftpb.MsgSnap {
		if err != nil {
			logWarning("snapshot at index %d could not be sent to node %d: %v",
				msg.Snapshot.Metadata.Index, msg.To, err)
			raftNode.ReportSnapshot(msg.To, raft.SnapshotFailure)
		} else {
			statSnapshotsSent.Add(1)
			logInfo("sent snapshot at index %d to node %d",
				msg.Snapshot.Metadata.Index, msg.To)
			raftNode.ReportSnapshot(msg.To, raft.SnapshotFinish)
		}
	}
}

// sendMessage sends a Raft message to a peer, returning an error if it could
// not be written to the peer's connection.
func sendMessage(msg raftpb.Message) error {
	debugLog("Sending message to node %d: type=%s", msg.To, msg.Type)

	// Avoid sending messages to self
	if msg.To == raftConfig.ID {
		debugLog("Skipping sending message to self (node %d)", msg.To)
		raftNode.Step(raftCtx, msg) // Process message locally for self
		return nil
	}

	nodesMutex.RLock()
	address, ok := nodes[msg.To]
	nodesMutex.RUnlock()

	if !ok {
		debugLog("Attempted to send message to unknown node %d", msg.To)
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
	return sendOnConnection(managedConn, msg)
}

// sendOnConnection writes a message to a peer's connection, and drops the
// connection if that fails.
func sendOnConnection(managedConn *ManagedConnection, msg raftpb.Message) error {
	if !isMemberDescription(msg) && !peerOrigins.admits(msg.To, managedConn.Conn) {
		return fmt.Errorf("node %d has not shown that it belongs to this cluster", msg.To)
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
		logError("Failed to write message length to node %d (%s): %v", msg.To, managedConn.Conn.RemoteAddr(), err)
		dropConn(msg.To, managedConn.Conn)
		return err
	}

	// Then send the message data
	if _, err := managedConn.Conn.Write(data); err != nil {
		logError("Failed to write message data to node %d (%s): %v", msg.To, managedConn.Conn.RemoteAddr(), err)
		dropConn(msg.To, managedConn.Conn)
		return err
	}

	managedConn.LastActivity = time.Now()
	atomic.AddInt64(&messagesProcessed, 1)
	if msg.Type == raftpb.MsgHeartbeat {
		atomic.AddInt64(&heartbeatsSent, 1)
	}
	debugLog("Sent message to node %d (type=%s, from=%d, term=%d)", msg.To, msg.Type.String(), msg.From, msg.Term)
	return nil
}

// updateSharedMemoryClusterState updates the internal cluster state
func updateSharedMemoryClusterState(leaderID int64, currentTerm int64, state string) {
	raftMutex.Lock()
	defer raftMutex.Unlock()

	debugLog("Updating internal cluster state: leader=%d, term=%d, state=%s", leaderID, currentTerm, state)

	// Update the internal cluster state
	clusterStateMu.Lock()
	defer clusterStateMu.Unlock()
	clusterState.LeaderID = uint64(leaderID)
	clusterState.CurrentTerm = uint64(currentTerm)
	clusterState.State = state

	debugLog("Internal cluster state updated: %+v", clusterState)
}

//export pgraft_go_update_cluster_state
func pgraft_go_update_cluster_state(leaderID C.longlong, currentTerm C.longlong, state *C.char) C.int {
	// This function will be called from C to update the cluster state
	debugLog("pgraft_go_update_cluster_state called: leader=%d, term=%d, state=%s", int64(leaderID), int64(currentTerm), C.GoString(state))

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
		debugLog("ERROR - Raft node is nil, cannot trigger heartbeat")
		return -1
	}

	status := raftNode.Status()
	if status.RaftState != raft.StateLeader {
		debugLog("WARNING - Not leader, cannot trigger heartbeat")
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

func main() {
	// This is required for building as a shared library
}
